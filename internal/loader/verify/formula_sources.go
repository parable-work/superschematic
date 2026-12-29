package verify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// FormulaSource is one formula field that gives its source (#1314), with
// the TypeScript types a check holds the source to: what the source is
// handed where it runs, which is not what the ORM shows of the same fields,
// and what a settle takes of it.
type FormulaSource struct {
	// Type and Field are the table and its formula field, and Owner the
	// schema file that declares the table.
	Type, Field, Owner string
	Source             string
	Inputs             []FormulaSourceInput
	// Answer is the type of a value the field takes. Every formula may
	// give none.
	Answer string
}

// FormulaSourceInput is one input of a FormulaSource.
type FormulaSourceInput struct {
	// Name is the input as the field's from names it (customer.tier).
	Name string
	Type string
	// Optional says a row may hold no value of it, which the source is
	// handed as no member.
	Optional bool
	// Formula is the formula field of the same row the input is, when that
	// field gives its source too: it holds no value only when that source
	// gives none, since a formula runs after the ones it reads.
	Formula string
}

// FormulaHost is a kind of host that runs a schema's formulas: two hold
// some of a row's values in another form.
type FormulaHost int

const (
	// GeneratedHost is a server generated from the schema.
	GeneratedHost FormulaHost = iota

	// RuntimeHost is runtime mode, which serves the published documents.
	RuntimeHost
)

// FormulaSources are the formula fields of schema that give their source,
// by table and in the order each config writes them, typed as host hands
// their inputs. enums are the enums of other services the fields name. A
// table whose Formulas config has a problem, which CheckBehaviors reports,
// gives none.
func FormulaSources(schema *ir.Schema, enums map[string]*ir.EnumDef, host FormulaHost) []FormulaSource {
	var out []FormulaSource
	for _, name := range sortedKeys(schema.Types) {
		td := schema.Types[name]
		config, ok := formulasOf(td)
		if !ok || !config.givesSource() || formulasProblem(schema, td, config) != "" {
			continue
		}
		types := sourceTypes{schema: schema, enums: enums, host: host}
		for i, field := range config.names {
			given := config.given[field]
			if given.Source == nil {
				continue
			}
			source := FormulaSource{Type: td.Name, Field: field, Owner: td.Owner, Source: *given.Source, Answer: types.answer(td, field)}
			for _, input := range config.from[i] {
				if !slices.ContainsFunc(source.Inputs, func(one FormulaSourceInput) bool { return one.Name == input }) {
					source.Inputs = append(source.Inputs, types.input(td, config, input))
				}
			}
			out = append(out, source)
		}
	}
	return out
}

// givesSource says whether a formula of the config gives its source.
func (c formulasConfig) givesSource() bool {
	return slices.ContainsFunc(c.names, func(name string) bool { return c.given[name].Source != nil })
}

// ReportFormulaSource reports an error of source at a line and a column of
// its text.
func (r *Result) ReportFormulaSource(source FormulaSource, line, col int, message string) {
	r.errorf(source.Owner, "type %s: behavior %s config: fields: %s's source, line %d, column %d: %s", source.Type, formulasBehavior, source.Field, line, col, message)
	r.Errors[len(r.Errors)-1].Source = &SourcePlace{Type: source.Type, Field: source.Field, Line: line, Col: col, Msg: message}
}

// sourceTypes writes the TypeScript types of what a formula's source is
// handed.
type sourceTypes struct {
	schema *ir.Schema
	enums  map[string]*ir.EnumDef
	host   FormulaHost
}

// input is one input of a formula of td, as inputs_of
// (runtime/engine/rust/rules-behaviors/src/formulas.rs) hands it.
func (t sourceTypes) input(td *ir.TypeDef, config formulasConfig, input string) FormulaSourceInput {
	out := FormulaSourceInput{Name: input}
	if at := slices.Index(config.setNames, input); at >= 0 {
		out.Type, out.Optional = t.set(config.sets[at])
		return out
	}
	if lookup, field, ok := config.row(input); ok {
		// No row may have the key, and none may come before.
		of := td
		if lookup != nil {
			of = t.schema.Types[lookup.schema]
		}
		out.Type, _ = t.field(of, field)
		out.Optional = true
		return out
	}
	if strings.Contains(input, ".") {
		// A relation that is not set, and a row that is gone, give none.
		of, field := formulaPathEnd(t.schema, td, input)
		out.Type, _ = t.field(of, field)
		out.Optional = true
		return out
	}
	out.Type, out.Optional = t.field(td, input)
	if given, ok := config.given[input]; ok && given.Source != nil && !given.Overridable {
		out.Optional, out.Formula = false, input
	}
	return out
}

// set is what a set gives: its fold's number, which a min and a max of no
// rows do not have, or the fields it names of each row.
func (t sourceTypes) set(set formulaSet) (kind string, optional bool) {
	if set.Fold != nil {
		return "number", *set.Fold == "min" || *set.Fold == "max"
	}
	linking := t.schema.Types[set.Schema]
	members := make([]string, len(set.Fields))
	for i, name := range set.Fields {
		kind, optional := t.field(linking, name)
		members[i] = member(name, kind, optional)
	}
	return "{ " + strings.Join(members, "; ") + " }[]", false
}

// field is the type of a field of td the core holds, and whether a row may
// hold no value of it.
func (t sourceTypes) field(td *ir.TypeDef, name string) (kind string, optional bool) {
	if td == nil {
		return "any", true
	}
	columns := behaviorlayout.SpecFields(t.schema, td)
	at := slices.IndexFunc(columns, func(column behaviorlayout.Column) bool { return column.Field == name })
	if at < 0 {
		return "any", true
	}
	column := columns[at]
	for _, fd := range td.Fields {
		if fd == nil || fd.Owned() {
			continue
		}
		switch {
		case fd.Name == name:
			return t.held(fd, column), !fd.Required
		case fd.Name+"Id" == name && sqlutil.IsTableRelation(t.schema, fd):
			return t.value(column.Type), !fd.Required
		}
	}
	return t.value(column.Type), true
}

// held is the type of an own field's value.
func (t sourceTypes) held(fd *ir.FieldDef, column behaviorlayout.Column) string {
	ref := fd.TypeRef
	if td := t.schema.Types[ref.Name]; td != nil && fd.JsonField {
		return shaped(ref, t.object(td, nil))
	}
	if !ref.IsArray && !ref.IsMap && !ref.IsArrayOfArrays {
		return t.value(column.Type)
	}
	return shaped(ref, t.nested(ref.Name, nil))
}

// shaped is the list or the map ref is of a type.
func shaped(ref ir.TypeRef, kind string) string {
	list := "(" + kind + ")[]"
	switch {
	case ref.IsMap && ref.IsArray:
		return "{ [key: string]: " + list + " }"
	case ref.IsMap:
		return "{ [key: string]: " + kind + " }"
	case ref.IsArrayOfArrays:
		return list + "[]"
	case ref.IsArray:
		return list
	}
	return kind
}

// value is the type of one value of the IR type name as the core holds it.
func (t sourceTypes) value(name string) string {
	switch {
	case behaviorlayout.ConvertOf(name) == behaviorlayout.ConvertEpochMillis:
		// A generated server's adapter holds an instant as epoch
		// milliseconds, and the handler as the text toISOString writes.
		if t.host == RuntimeHost {
			return "string"
		}
		return "number"
	case t.decimal(name) && t.host == RuntimeHost:
		return "number"
	}
	return t.nested(name, nil)
}

// decimal says whether name is a scalar of NUMERIC columns.
func (t sourceTypes) decimal(name string) bool {
	scalar := t.schema.Scalars[name]
	return scalar != nil && strings.EqualFold(scalar.TypeMappings["sql"], "NUMERIC")
}

// nested is the type of one value of the IR type name inside a list, a map
// or a JSON object, where no host converts it, and of one a host does not
// convert anywhere. A type the schema does not say the values of is any.
func (t sourceTypes) nested(name string, within []string) string {
	if enum := t.enum(name); enum != nil {
		values := make([]string, len(enum.Values))
		for i, value := range enum.Values {
			values[i] = quoted(value.Serialized())
		}
		if len(values) == 0 {
			return "string"
		}
		return strings.Join(values, " | ")
	}
	if td := t.schema.Types[name]; td != nil && (td.JsonField || td.Role != ir.RoleDBTable) {
		return t.object(td, within)
	}
	switch name {
	case "string", "String", "ID":
		return "string"
	case "number", "Float", "Int":
		return "number"
	case "boolean", "Boolean":
		return "boolean"
	}
	scalar := t.schema.Scalars[name]
	switch {
	case scalar == nil || scalar.IsAnyJSON() || scalar.StructuredJSONType() != "":
		return "any"
	case t.decimal(name):
		// pg reads a NUMERIC as its text, and to_jsonb as a number.
		return "string | number"
	}
	switch scalar.LanguagePrimitive {
	case ir.LanguageString:
		return "string"
	case ir.LanguageNumber:
		return "number"
	case ir.LanguageBoolean:
		return "boolean"
	}
	return "any"
}

// object is the type of the JSON of the class td, whose values are as they
// were written, null among them. within are the classes it is written
// inside of: one that holds itself is any there, since a type written out
// has no name to come back to.
func (t sourceTypes) object(td *ir.TypeDef, within []string) string {
	if slices.Contains(within, td.Name) {
		return "any"
	}
	within = append(slices.Clone(within), td.Name)
	members := []string{}
	for _, fd := range td.Fields {
		if fd == nil || fd.Owned() {
			continue
		}
		kind := shaped(fd.TypeRef, t.nested(fd.TypeRef.Name, within))
		if !fd.Required {
			kind += " | null"
		}
		members = append(members, member(fd.Name, kind, !fd.Required))
	}
	return "{ " + strings.Join(members, "; ") + " }"
}

func (t sourceTypes) enum(name string) *ir.EnumDef {
	if enum := t.schema.Enums[name]; enum != nil {
		return enum
	}
	return t.enums[name]
}

// answer is the type of a value a settle takes for a formula field: what
// the field's output holds it to, which a generated server has of
// behaviorlayout.FormulaOutput. The handler's (derived_output,
// runtime/engine/rust/rules-handler) is the same but for an instant, which
// it takes as it gives one.
func (t sourceTypes) answer(td *ir.TypeDef, field string) string {
	if fd := fieldNamedIn(td, field); fd != nil && t.host == RuntimeHost && behaviorlayout.ConvertOf(fd.TypeRef.Name) == behaviorlayout.ConvertEpochMillis {
		return t.value(fd.TypeRef.Name)
	}
	var output struct {
		Type json.RawMessage `json:"type"`
		Enum []*string       `json:"enum"`
	}
	if json.Unmarshal(behaviorlayout.FormulaOutput(t.schema, td, field), &output) != nil {
		return "any"
	}
	if len(output.Enum) > 0 {
		var values []string
		for _, value := range output.Enum {
			if value != nil {
				values = append(values, quoted(*value))
			}
		}
		return strings.Join(values, " | ")
	}
	var kinds []string
	if json.Unmarshal(output.Type, &kinds) != nil {
		var kind string
		if json.Unmarshal(output.Type, &kind) != nil {
			return "any"
		}
		kinds = []string{kind}
	}
	switch kinds[0] {
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	}
	// A scalar that is a number is one here whatever its name, as the
	// handler's output of it is, though FormulaOutput knows a number by its
	// name alone: an answer is of the field's type.
	if fd := fieldNamedIn(td, field); fd != nil {
		if scalar := t.schema.Scalars[fd.TypeRef.Name]; scalar != nil && scalar.LanguagePrimitive == ir.LanguageNumber {
			return "number"
		}
	}
	return "string"
}

// member writes one member of an object type.
func member(name, kind string, optional bool) string {
	if optional {
		return fmt.Sprintf("%s?: %s", quoted(name), kind)
	}
	return fmt.Sprintf("%s: %s", quoted(name), kind)
}

// quoted writes a text as a TypeScript string literal, its characters as
// they are, so a message shows a name as the schema writes it.
func quoted(text string) string {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	// A string always encodes.
	_ = encoder.Encode(text)
	return strings.TrimSuffix(b.String(), "\n")
}
