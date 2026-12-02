package rustsdkgen

import (
	"strings"
	"testing"
)

// TestSDKInputCheckHoldsAnEmptyTextToItsMinLength: the SDK's check of an
// input before it is sent reads an empty text in a required field as
// missing only when the field declares no minLength. A field that declares
// one is held to it by the length check, so minLength 0 takes an empty
// text, as the API's route does.
func TestSDKInputCheckHoldsAnEmptyTextToItsMinLength(t *testing.T) {
	runtime := nestedArraysSDKSource(t)("src", "runtime.rs")
	for _, want := range []string{
		"if schema_expects_string(field_schema, schemas)\n                            && !schema_declares_min_length(field_schema, schemas)",
		"fn schema_declares_min_length(schema: &Value, schemas: &serde_json::Map<String, Value>) -> bool {",
	} {
		if !strings.Contains(runtime, want) {
			t.Errorf("src/runtime.rs lacks %q", want)
		}
	}
}

// emptyTextUnitTest is a test module appended to src/runtime.rs of the
// fixture-nested-arrays-api SDK crate, which TestNestedArraysSDKCrateBuildsAndRuns
// builds and runs: the check of an object against its schema, for an empty
// text in a required field.
const emptyTextUnitTest = `
#[cfg(test)]
mod empty_text_tests {
    use super::*;
    use serde_json::json;

    /// The errors of {"text": <text>} against an object whose required
    /// field text has the schema field, with schemas to refer to.
    fn errors_of(field: Value, schemas: Value, text: &str) -> Vec<String> {
        let schema = json!({
            "type": "object",
            "properties": { "text": field },
            "required": ["text"],
        });
        let schemas = schemas.as_object().cloned().unwrap_or_default();
        let mut errors = Vec::new();
        validate_object_value(&json!({ "text": text }), &schema, &schemas, "input", &mut errors);
        errors
    }

    #[test]
    fn an_empty_text_is_missing_where_no_min_length_is_declared() {
        let errors = errors_of(json!({ "type": "string", "maxLength": 10 }), json!({}), "");
        assert_eq!(errors, vec!["input.text: required field".to_string()]);
    }

    #[test]
    fn min_length_zero_takes_an_empty_text() {
        let errors = errors_of(json!({ "type": "string", "minLength": 0, "maxLength": 10 }), json!({}), "");
        assert!(errors.is_empty(), "{errors:?}");
    }

    #[test]
    fn a_min_length_above_zero_refuses_an_empty_text_as_too_short() {
        let errors = errors_of(json!({ "type": "string", "minLength": 2 }), json!({}), "");
        assert_eq!(errors, vec!["input.text: must be at least 2 characters".to_string()]);
    }

    #[test]
    fn a_min_length_is_found_through_a_reference() {
        let schemas = json!({
            "Body": { "type": "string", "minLength": 0 },
            "Name": { "type": "string" },
            "Loop": { "$ref": "#/components/schemas/Loop" },
        });
        let body = errors_of(json!({ "$ref": "#/components/schemas/Body" }), schemas.clone(), "");
        assert!(body.is_empty(), "{body:?}");
        let name = errors_of(json!({ "$ref": "#/components/schemas/Name" }), schemas.clone(), "");
        assert_eq!(name, vec!["input.text: required field".to_string()]);
        // A reference that leads back to itself ends, with no minLength found.
        let schemas = schemas.as_object().cloned().unwrap_or_default();
        assert!(!schema_declares_min_length(&json!({ "$ref": "#/components/schemas/Loop" }), &schemas));
    }

    #[test]
    fn a_text_that_is_not_empty_is_held_to_its_bounds_alone() {
        let errors = errors_of(json!({ "type": "string", "minLength": 0, "maxLength": 3 }), json!({}), "four");
        assert_eq!(errors, vec!["input.text: must be at most 3 characters".to_string()]);
    }
}
`
