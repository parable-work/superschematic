package pygen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// JSONSchemaDraft202012 is the $schema value PydanticModelJSONSchema adds.
const JSONSchemaDraft202012 = "https://json-schema.org/draft/2020-12/schema"

// PydanticModelJSONSchema returns the JSON Schema of the generated Pydantic
// model typeName, with the bytes that Python writes for
//
//	schema = Model.model_json_schema(by_alias=True)
//	schema["$schema"] = JSONSchemaDraft202012
//	json.dumps(schema, indent=2, sort_keys=True) + "\n"
//
// It reads the ModuleOutput that the types.py and scalars.py templates
// render, so the schema follows the model WriteTypes writes. A tool that
// checks values against a model's schema without running Python, or that
// compares a stored schema with it byte for byte, reads it here (a Prefect
// deployment's parameter schema, say).
//
// It supports the shapes a parameter contract uses: the schema's own object
// types, standard scalars, the string, number and boolean primitives,
// lists, maps and optional fields. Any other shape returns an error that
// names it, because Pydantic would write a schema this function does not
// model.
func PydanticModelJSONSchema(output *ModuleOutput, typeName string) ([]byte, error) {
	b := pydanticSchemaBuilder{
		types:   make(map[string]*codegen.TypeInfo, len(output.Types)),
		scalars: codegen.BuildScalarMap(output.Scalars),
		defs:    map[string]any{},
	}
	for i := range output.Types {
		b.types[output.Types[i].Name] = &output.Types[i]
	}

	root, ok := b.types[typeName]
	if !ok {
		return nil, fmt.Errorf("pydantic schema: %s is not a model of schema %s", typeName, output.SchemaName)
	}
	b.visiting = map[string]bool{typeName: true}
	rootSchema, err := b.model(root)
	if err != nil {
		return nil, fmt.Errorf("pydantic schema for %s: %w", typeName, err)
	}
	if len(b.defs) > 0 {
		rootSchema["$defs"] = b.defs
	}
	rootSchema["$schema"] = JSONSchemaDraft202012

	var buf bytes.Buffer
	if err := writePythonJSON(&buf, rootSchema, 0); err != nil {
		return nil, fmt.Errorf("pydantic schema for %s: %w", typeName, err)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

type pydanticSchemaBuilder struct {
	types    map[string]*codegen.TypeInfo
	scalars  codegen.ScalarMap
	defs     map[string]any
	visiting map[string]bool
}

// model is a class's schema: Pydantic's model schema with the class
// docstring that types.tmpl writes.
func (b *pydanticSchemaBuilder) model(t *codegen.TypeInfo) (map[string]any, error) {
	properties := map[string]any{}
	required := []any{}
	for i := range t.Fields {
		field := &t.Fields[i]
		property, isRequired, err := b.field(field)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t.Name, field.Name, err)
		}
		properties[field.Name] = property
		if isRequired {
			required = append(required, field.Name)
		}
	}

	// The docstring's value is pythonDocText of the doc (pythonDocstring).
	doc := t.Name + " type"
	if t.Doc() != "" {
		doc = pythonDocText(t.Doc())
	}
	out := map[string]any{
		"description": cleandoc("\n    " + doc + "\n    "),
		"properties":  properties,
		"title":       t.Name,
		"type":        "object",
	}
	if t.StrictJSON {
		// types.tmpl writes extra='forbid'.
		out["additionalProperties"] = false
	}
	if len(required) > 0 {
		out["required"] = required
	}
	return out, nil
}

// field is one property: the field line of types.tmpl, with Pydantic's
// title rule.
func (b *pydanticSchemaBuilder) field(f *codegen.FieldInfo) (map[string]any, bool, error) {
	switch {
	case f.RequiredNull:
		return nil, false, fmt.Errorf("a required-null field is not supported")
	case f.IsRelation:
		return nil, false, fmt.Errorf("a relation field is not supported")
	case f.Default != nil:
		return nil, false, fmt.Errorf("a field with @default is not supported")
	case isVersionField(*f):
		return nil, false, fmt.Errorf("the row version field is not supported")
	}
	// A field whose Python type is not the one its schema type maps to (a
	// union member's Literal discriminator, say) has a schema this function
	// does not model.
	if mapped := fieldTypeMapperPython(f.Type, f.ArrayDepth(), f.IsMap, f.Required, b.scalars); f.TargetType != mapped {
		return nil, false, fmt.Errorf("its Python type %s is not the %s its schema type maps to, which is not supported", f.TargetType, mapped)
	}

	// The type fieldValueTypeMapperPython writes: the entries of a map that
	// is not required are "| None", inside its lists when it holds lists.
	value, isRef, err := b.value(f.Type)
	if err != nil {
		return nil, false, err
	}
	if f.IsMap && !f.Required {
		value, isRef = pydanticNullable(value), false
	}
	for depth := f.ArrayDepth(); depth > 0; depth-- {
		value, isRef = map[string]any{"items": value, "type": "array"}, false
	}
	if f.IsMap {
		value, isRef = map[string]any{"additionalProperties": value, "type": "object"}, false
	}

	property := value
	if !f.Required {
		// Optional[...] = Field(default=None, ...)
		property = pydanticNullable(value)
		property["default"] = nil
	}
	// Pydantic sets no title on a field whose schema is a model reference,
	// with or without Optional. The title comes from the key the schema
	// writes the field under, its alias.
	if !isRef {
		property["title"] = pythonTitle(f.Name)
	}
	return property, f.Required, nil
}

// pydanticNullable is the schema of "value | None".
func pydanticNullable(value map[string]any) map[string]any {
	return map[string]any{"anyOf": []any{value, map[string]any{"type": "null"}}}
}

// value is the schema of one type name. isRef reports a model reference.
func (b *pydanticSchemaBuilder) value(typeName string) (map[string]any, bool, error) {
	if scalar, ok := b.scalars[typeName]; ok {
		out, err := pydanticScalarSchema(scalar)
		return out, false, err
	}
	switch typeName {
	case codegen.PrimitiveString:
		return map[string]any{"type": "string"}, false, nil
	case codegen.PrimitiveNumber:
		return map[string]any{"type": "number"}, false, nil
	case codegen.PrimitiveBoolean:
		return map[string]any{"type": "boolean"}, false, nil
	}
	model, ok := b.types[typeName]
	if !ok {
		return nil, false, fmt.Errorf("type %s is not a scalar or a model of this schema; enums, unions and imported types are not supported", typeName)
	}
	ref := map[string]any{"$ref": "#/$defs/" + typeName}
	if b.visiting[typeName] {
		return nil, false, fmt.Errorf("recursive model %s is not supported", typeName)
	}
	if _, done := b.defs[typeName]; done {
		return ref, true, nil
	}
	b.visiting[typeName] = true
	def, err := b.model(model)
	delete(b.visiting, typeName)
	if err != nil {
		return nil, false, err
	}
	b.defs[typeName] = def
	return ref, true, nil
}

// pydanticScalarSchema is the schema of the "Standard scalar type" branch
// of scalars.tmpl: Annotated[<base>, Field(...)].
func pydanticScalarSchema(s *codegen.ScalarInfo) (map[string]any, error) {
	// The branches of scalars.tmpl before "Standard scalar type", in order.
	if s.Traits.IsDateTimeLike || isPythonDecimal(*s) || s.Name == "Generic.JSON" ||
		(s.Traits.IsJSONLike && !pythonParsesJSON(*s)) || (s.Traits.IsLocationLike && !pythonParsesJSON(*s)) {
		return nil, fmt.Errorf("scalar %s is not a standard scalar", s.Name)
	}
	if lib := pythonScalarLibType(*s); lib != "" {
		return nil, fmt.Errorf("scalar %s has the scalar library's type %s, which is not supported", s.Name, lib)
	}
	var out map[string]any
	base := pythonScalarType(s.TargetType)
	switch base {
	case "str":
		out = map[string]any{"type": "string"}
	case "int":
		out = map[string]any{"type": "integer"}
	case "float":
		out = map[string]any{"type": "number"}
	case "bool":
		out = map[string]any{"type": "boolean"}
	case "Dict[str, str]", "dict[str, str]":
		out = map[string]any{"additionalProperties": map[string]any{"type": "string"}, "type": "object"}
	default:
		return nil, fmt.Errorf("scalar %s has Python type %s, which is not supported", s.Name, base)
	}
	// Field's own rule for each base: a length is a string's, a pattern a
	// string's, a bound a number's. Pydantic refuses the others when it
	// builds the alias, or writes a keyword this function does not model.
	isString, isNumber := base == "str", base == "int" || base == "float"
	switch {
	case (s.MinLength > 0 || s.MaxLength > 0) && !isString:
		return nil, fmt.Errorf("scalar %s: a length limit on a %s is not supported", s.Name, base)
	case s.Pattern != "" && !isString:
		return nil, fmt.Errorf("scalar %s: a pattern on a %s is not supported", s.Name, base)
	case (s.Minimum != nil || s.Maximum != nil) && !isNumber:
		return nil, fmt.Errorf("scalar %s: a bound on a %s is not supported", s.Name, base)
	}
	// The Python string literal holds asciiArrows(doc); see pythonString.
	out["description"] = asciiArrows(codegen.DocText(s.Description, s.Comment))
	if s.MaxLength > 0 {
		out["maxLength"] = s.MaxLength
	}
	if s.MinLength > 0 {
		out["minLength"] = s.MinLength
	}
	if s.Pattern != "" {
		// The value of the raw string re.compile reads.
		out["pattern"] = pythonRawString(pythonPattern(s.Pattern))
	}
	if s.Minimum != nil {
		out["minimum"] = *s.Minimum
	}
	if s.Maximum != nil {
		out["maximum"] = *s.Maximum
	}
	if s.Example != "" {
		example, err := pydanticExample(s)
		if err != nil {
			return nil, fmt.Errorf("scalar %s: %w", s.Name, err)
		}
		out["examples"] = []any{example}
	}
	return out, nil
}

// pydanticExample is the value of the literal pythonExample writes: the
// decoded JSON value for a scalar whose wrapper parses JSON, and the
// example text otherwise.
func pydanticExample(s *codegen.ScalarInfo) (any, error) {
	if pythonParsesJSON(*s) {
		if _, err := pythonJSONLiteral(s.Example); err == nil {
			decoder := json.NewDecoder(strings.NewReader(s.Example))
			decoder.UseNumber()
			var value any
			if err := decoder.Decode(&value); err != nil {
				return nil, err
			}
			if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("trailing data after the example's JSON value")
			}
			return pydanticJSONValue(value)
		}
	}
	return asciiArrows(s.Example), nil
}

// pydanticJSONValue is a decoded JSON value as writePythonJSON takes it. A
// number that is not an integer is refused: Python writes a float's repr,
// which this function does not model.
func pydanticJSONValue(value any) (any, error) {
	switch v := value.(type) {
	case json.Number:
		n, err := strconv.ParseInt(v.String(), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("the number %s in an example is not an integer, which is not supported", v)
		}
		return n, nil
	case []any:
		for i := range v {
			item, err := pydanticJSONValue(v[i])
			if err != nil {
				return nil, err
			}
			v[i] = item
		}
	case map[string]any:
		for _, key := range sortedMapKeys(v) {
			item, err := pydanticJSONValue(v[key])
			if err != nil {
				return nil, err
			}
			v[key] = item
		}
	}
	return value, nil
}

// sortedMapKeys is object's keys in order.
func sortedMapKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// pythonTitle is Pydantic's default field title:
// name.title().replace("_", " ").strip().
func pythonTitle(name string) string {
	var sb strings.Builder
	previousCased := false
	for _, r := range name {
		switch {
		case unicode.IsLetter(r) && !previousCased:
			sb.WriteRune(unicode.ToUpper(r))
		case unicode.IsLetter(r):
			sb.WriteRune(unicode.ToLower(r))
		case r == '_':
			sb.WriteRune(' ')
		default:
			sb.WriteRune(r)
		}
		previousCased = unicode.IsLetter(r)
	}
	return strings.TrimSpace(sb.String())
}

// cleandoc is the description Pydantic takes from a class docstring:
// inspect.cleandoc(cls.__doc__), where CPython 3.13 and later have already
// removed the docstring's indentation at compile time.
func cleandoc(doc string) string {
	return inspectCleandoc(compileCleanDoc(doc))
}

// docMargin is the least indentation of the lines after the first that hold
// more than spaces, or -1 when there is no such line.
func docMargin(lines []string) int {
	margin := -1
	for _, line := range lines[1:] {
		content := strings.TrimLeft(line, " ")
		if content == "" {
			continue
		}
		if indent := len(line) - len(content); margin < 0 || indent < margin {
			margin = indent
		}
	}
	return margin
}

// compileCleanDoc is CPython 3.13's _PyCompile_CleanDoc: strip the first
// line's leading spaces, and up to margin leading spaces of each later line.
func compileCleanDoc(doc string) string {
	lines := strings.Split(expandTabs(doc), "\n")
	margin := max(docMargin(lines), 0)
	lines[0] = strings.TrimLeft(lines[0], " ")
	for i := 1; i < len(lines); i++ {
		strip := 0
		for strip < margin && strip < len(lines[i]) && lines[i][strip] == ' ' {
			strip++
		}
		lines[i] = lines[i][strip:]
	}
	return strings.Join(lines, "\n")
}

// inspectCleandoc is Python's inspect.cleandoc. It drops only leading and
// trailing lines that are empty, not lines of spaces.
func inspectCleandoc(doc string) string {
	lines := strings.Split(expandTabs(doc), "\n")
	margin := docMargin(lines)
	lines[0] = strings.TrimLeft(lines[0], " ")
	if margin > 0 {
		for i := 1; i < len(lines); i++ {
			if len(lines[i]) >= margin {
				lines[i] = lines[i][margin:]
			} else {
				lines[i] = ""
			}
		}
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	return strings.Join(lines, "\n")
}

// expandTabs is Python's str.expandtabs() with its tab size of 8.
func expandTabs(s string) string {
	var sb strings.Builder
	column := 0
	for _, r := range s {
		switch r {
		case '\t':
			spaces := 8 - column%8
			sb.WriteString(strings.Repeat(" ", spaces))
			column += spaces
		case '\n', '\r':
			sb.WriteRune(r)
			column = 0
		default:
			sb.WriteRune(r)
			column++
		}
	}
	return sb.String()
}

// writePythonJSON writes value as json.dumps(value, indent=2,
// sort_keys=True) does: ", " becomes "," at a line end, keys are sorted, and
// every non-ASCII character is a \u escape.
func writePythonJSON(buf *bytes.Buffer, value any, depth int) error {
	newline := func(level int) {
		buf.WriteByte('\n')
		buf.WriteString(strings.Repeat("  ", level))
	}
	switch v := value.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		buf.WriteString(strconv.FormatBool(v))
	case int:
		buf.WriteString(strconv.Itoa(v))
	case int64:
		buf.WriteString(strconv.FormatInt(v, 10))
	case string:
		writePythonJSONString(buf, v)
	case []any:
		if len(v) == 0 {
			buf.WriteString("[]")
			return nil
		}
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			newline(depth + 1)
			if err := writePythonJSON(buf, item, depth+1); err != nil {
				return err
			}
		}
		newline(depth)
		buf.WriteByte(']')
	case map[string]any:
		if len(v) == 0 {
			buf.WriteString("{}")
			return nil
		}
		buf.WriteByte('{')
		for i, key := range sortedMapKeys(v) {
			if i > 0 {
				buf.WriteByte(',')
			}
			newline(depth + 1)
			writePythonJSONString(buf, key)
			buf.WriteString(": ")
			if err := writePythonJSON(buf, v[key], depth+1); err != nil {
				return err
			}
		}
		newline(depth)
		buf.WriteByte('}')
	default:
		return fmt.Errorf("a %T value is not supported", value)
	}
	return nil
}

func writePythonJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || (r >= 0x7f && r <= 0xffff):
				fmt.Fprintf(buf, `\u%04x`, r)
			case r > 0xffff:
				r1, r2 := utf16Surrogates(r)
				fmt.Fprintf(buf, `\u%04x\u%04x`, r1, r2)
			default:
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

func utf16Surrogates(r rune) (rune, rune) {
	if r > utf8.MaxRune {
		r = utf8.RuneError
	}
	r -= 0x10000
	return 0xd800 + (r>>10)&0x3ff, 0xdc00 + r&0x3ff
}
