package apigen

import (
	"bytes"
	"encoding/json"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// OpenAPIChecksKey is the vendor-extension key on the schema of a type with
// @check declarations, under the core's own prefix
// (Naming.VendorExtensionPrefix). It lists each by its name with its
// sentence and its two conditions, which name the type's properties.
const OpenAPIChecksKey = "x-superschematic-checks"

// addOpenAPIChecks describes the checks of each type the components are
// made from, the declarations under key.
func addOpenAPIChecks(components map[string]interface{}, types map[string]*ir.TypeDef, key string) {
	for name, typeDef := range types {
		if schemaObj, ok := components[name].(map[string]interface{}); ok && typeDef != nil {
			applyOpenAPIChecks(schemaObj, typeDef.Checks, key)
		}
	}
}

// applyOpenAPIChecks describes a type's checks on its schema: each sentence
// as a line of the description, for a person, and the whole declaration
// under key, for a program. JSON Schema has no word for a comparison of two
// properties.
func applyOpenAPIChecks(schemaObj map[string]interface{}, checks []*ir.CheckDef, key string) {
	if len(checks) == 0 {
		return
	}
	var lines strings.Builder
	if doc, _ := schemaObj["description"].(string); doc != "" {
		lines.WriteString(doc + "\n\n")
	}
	declared := make([]interface{}, 0, len(checks))
	for i, check := range checks {
		if i > 0 {
			lines.WriteString("\n")
		}
		lines.WriteString("- " + check.Message)
		of := map[string]interface{}{
			"name":    check.Name,
			"message": check.Message,
			"require": openAPICondition(check.Require),
		}
		if check.When != nil {
			of["when"] = openAPICondition(check.When)
		}
		declared = append(declared, of)
	}
	schemaObj["description"] = lines.String()
	schemaObj[key] = declared
}

// openAPICondition is the condition as plain JSON values, each number with
// all of its digits.
func openAPICondition(condition *ir.CheckCondition) interface{} {
	raw, err := json.Marshal(condition)
	if err != nil {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	return value
}
