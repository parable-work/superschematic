package sqlutil

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// JSONKind is the kind of JSON value a column holds, by the word both
// databases have for it (jsonb_typeof, json_type).
type JSONKind string

const (
	JSONArray  JSONKind = ir.JSONSchemaArrayType
	JSONObject JSONKind = ir.JSONSchemaObjectType
)

// Empty is the JSON of an empty value of the kind: [] or {}.
func (k JSONKind) Empty() string {
	switch k {
	case JSONArray:
		return "[]"
	case JSONObject:
		return "{}"
	}
	return ""
}

// JSONKindOf returns the kind of JSON value that the type of field says its
// column holds, of type columnType: an array for a list, an object for a
// map, for one value of a class, and for a scalar whose value is an object
// (Generic.StringMap). It is "" for a column that holds no JSON or any JSON
// value (Generic.JSON), for one that holds a member of a union, and for a
// document and an Encrypted<T> field. A native array of JSON values is no
// JSON list.
//
// structured is the scalar's StructuredJSON, "" for a type that is none, and
// other says that the type is an enum or a union.
func JSONKindOf(field *ir.FieldDef, columnType, structured string, scalar, other bool) JSONKind {
	ref := field.TypeRef
	switch {
	case field.EncryptedAtRest, field.IsRichText(), jsonCast(columnType) == "":
		return ""
	case ref.IsMap:
		return JSONObject
	case ref.IsArray:
		return JSONArray
	case scalar:
		return JSONKind(structured)
	case other, codegen.PrimitiveOf(ref.Name) != "":
		return ""
	}
	return JSONObject
}

// JSONKindIn is JSONKindOf of a field of schema whose type the schema holds.
func JSONKindIn(schema *ir.Schema, field *ir.FieldDef, columnType string) JSONKind {
	name := field.TypeRef.Name
	scalar := schema.Scalars[name]
	return JSONKindOf(field, columnType, scalar.StructuredJSONType(), scalar != nil, schema.Enums[name] != nil || schema.Unions[name] != nil)
}

// JSONKindDefault returns raw, the default of a field whose column holds a
// JSON value of kind, as the column's DEFAULT holds it: compact, its keys
// sorted. The error says why the column cannot hold it: it is no JSON of the
// kind, or a list of a length listMin and listMax leave out.
func JSONKindDefault(raw string, kind JSONKind, listMin, listMax *int) (string, error) {
	what := "a JSON object"
	if kind == JSONArray {
		what = "a JSON list"
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return "", fmt.Errorf("is not the text of %s", what)
	}
	switch value := value.(type) {
	case []any:
		switch {
		case kind != JSONArray:
			return "", fmt.Errorf("is a JSON list, and the column holds %s", what)
		case listMin != nil && len(value) < *listMin:
			return "", fmt.Errorf("has %d elements, and listMin is %d", len(value), *listMin)
		case listMax != nil && len(value) > *listMax:
			return "", fmt.Errorf("has %d elements, and listMax is %d", len(value), *listMax)
		}
	case map[string]any:
		if kind != JSONObject {
			return "", fmt.Errorf("is a JSON object, and the column holds %s", what)
		}
	default:
		return "", fmt.Errorf("is not the text of %s", what)
	}
	text, err := ir.CanonicalJSON(json.RawMessage(raw))
	if err != nil {
		return "", err
	}
	return string(text), nil
}

// jsonKindCheck is the predicate of a column that holds a JSON value of one
// kind, a list's length within bounds, on Postgres. jsonb_array_length
// fails on any other value, so a length is asked of a list alone. A SQL NULL
// passes, as it passes every check, and JSON's null does not.
func jsonKindCheck(column string, c Check) string {
	of := "jsonb"
	if c.JSONAsText {
		of = "json"
	}
	is := of + "_typeof(" + column + ") = '" + string(c.JSON) + "'"
	bounds := listBounds(of+"_array_length("+column+")", c.ListMin, c.ListMax)
	if bounds == "" {
		return is
	}
	return column + " IS NULL OR CASE WHEN " + is + " THEN " + bounds + " ELSE false END"
}

// sqliteJSONKindCheck is jsonKindCheck on SQLite, whose json_array_length
// answers 0 for a value that is no list.
func sqliteJSONKindCheck(column string, kind JSONKind, listMin, listMax *int) string {
	is := "json_type(" + column + ") = '" + string(kind) + "'"
	if bounds := listBounds("json_array_length("+column+")", listMin, listMax); bounds != "" {
		return is + " AND " + bounds
	}
	return is
}

// listBounds holds length, an expression, to the bounds of a list, or is ""
// without one.
func listBounds(length string, listMin, listMax *int) string {
	var terms []string
	if listMin != nil {
		terms = append(terms, fmt.Sprintf("%s >= %d", length, *listMin))
	}
	if listMax != nil {
		terms = append(terms, fmt.Sprintf("%s <= %d", length, *listMax))
	}
	return strings.Join(terms, " AND ")
}
