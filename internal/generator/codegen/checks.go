package codegen

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// CheckRead is a field the @check declarations of a type read.
type CheckRead struct {
	Field FieldInfo

	// RelatedKey names the field of the related type that holds its key,
	// when Field is a to-one relation: a check compares the ids a table
	// holds, and a generated type holds the related row in their place.
	RelatedKey string
}

// checkReads returns the fields the checks of def read, in the order the
// type declares them.
func checkReads(def *ir.TypeDef, fields []FieldInfo, schema *ir.Schema) []CheckRead {
	if len(def.Checks) == 0 {
		return nil
	}
	read := map[string]bool{}
	for _, check := range def.Checks {
		for _, name := range check.Reads() {
			read[name] = true
		}
	}
	var reads []CheckRead
	for i, field := range def.Fields {
		if !read[field.Name] {
			continue
		}
		of := CheckRead{Field: fields[i]}
		if field.Relation != nil && !field.TypeRef.IsArray && !field.TypeRef.IsMap && !field.JsonField {
			if key := ir.RelatedKeyField(schema.Types[field.TypeRef.Name]); key != nil {
				of.RelatedKey = key.Name
			}
		}
		reads = append(reads, of)
	}
	return reads
}

// CheckJSON is a check as one line of JSON, the form every generated
// validator holds it in, each field by the name names gives it. A number of
// more than 15 digits is written as the text of its digits when a floating
// number would lose some, as in JavaScript.
func CheckJSON(check *ir.CheckDef, names map[string]string, floats bool) (string, error) {
	check = check.Rename(names)
	// The class it comes from is a word for the reader here, and the name
	// of its service is no concern of a client's.
	check.From, check.InheritedFrom = check.From[strings.LastIndex(check.From, ".")+1:], ""
	if floats {
		check.Tests(func(_ string, test *ir.CheckTest) {
			for _, operand := range test.Operands() {
				operand.Literal = exactText(operand.Literal)
			}
			for _, list := range [][]any{test.In, test.NotIn} {
				for i, value := range list {
					list[i] = exactText(value)
				}
			}
		})
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(check); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// exactText is a number as the text of its digits when a floating number would
// not hold it: it has more than 15 of them, or is larger or smaller than one
// gets.
func exactText(value any) any {
	number, ok := value.(json.Number)
	if !ok {
		return value
	}
	digits := strings.Trim(number.String(), "-.0")
	if float, err := number.Float64(); digits == "" || len(digits) <= 15 && err == nil && math.Abs(float) > 1e-307 {
		return value
	}
	return number.String()
}

// CheckNames maps each field the checks read to the name of gives it, for
// CheckJSON, or returns nil when every name stays.
func CheckNames(reads []CheckRead, of func(FieldInfo) string) map[string]string {
	names := map[string]string{}
	for _, read := range reads {
		if name := of(read.Field); name != read.Field.Name {
			names[read.Field.Name] = name
		}
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// HasChecks reports whether any of the types has a check.
func HasChecks(types []TypeInfo) bool {
	return slices.ContainsFunc(types, func(t TypeInfo) bool { return len(t.Checks) > 0 })
}
