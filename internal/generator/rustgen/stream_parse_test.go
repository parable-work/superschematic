package rustgen

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

func streamParitySchema() *ir.Schema {
	schema := validatorCasesSchema()
	minSeq, maxSeq := int64(0), int64(10)
	schema.Scalars["Generic.Int64"] = &ir.ScalarDef{
		Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber, Primitive: "Int64",
		Minimum: &minSeq, Maximum: &maxSeq,
	}
	defTier, defCount, defActive := "FREE", "7", "true"
	minTags, maxTags, maxTagLen := 1, 3, 6
	minScore, maxScore := 0.0, 100.0
	schema.Types["FlatEvent"] = &ir.TypeDef{
		Name: "FlatEvent",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "count", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true, Default: &defCount},
			{Name: "score", TypeRef: ir.TypeRef{Name: "number"}, ValidateMin: &minScore, ValidateMax: &maxScore},
			{Name: "active", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true, Default: &defActive},
			{Name: "tier", TypeRef: ir.TypeRef{Name: "Tier"}, Required: true, Default: &defTier},
			{Name: "handle", TypeRef: ir.TypeRef{Name: "Test.Handle"}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, ValidateListMin: &minTags, ValidateListMax: &maxTags, ValidateMaxLength: &maxTagLen},
			{Name: "tiers", TypeRef: ir.TypeRef{Name: "Tier", IsArray: true}},
		},
	}
	schema.Types["LenientEvent"] = &ir.TypeDef{
		Name:               "LenientEvent",
		Role:               ir.RoleEmbeddedStruct,
		AllowUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "tier", TypeRef: ir.TypeRef{Name: "Tier"}, Required: true, Default: &defTier},
		},
	}
	return schema
}

// TestParseBytesUsesZeroDomStreaming verifies that eligible flat structs emit
// the single-pass zero-DOM streaming Visitor instead of falling back to
// serde_json::Value.
func TestParseBytesUsesZeroDomStreaming(t *testing.T) {
	output, err := Generate(streamParitySchema(), Options{
		SchemaName: "stream-parity",
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	byName := map[string]TypeValidator{}
	for _, tv := range output.Validators.Types {
		byName[tv.Name] = tv
	}
	for _, wantStream := range []string{"Settings", "FlatEvent", "LenientEvent"} {
		if byName[wantStream].Stream == nil {
			t.Errorf("%s should use zero-DOM streaming parse_bytes, got fallback", wantStream)
		}
	}
	if byName["Account"].Stream != nil {
		t.Errorf("Account (maps + nested objects) should use fallback parse_bytes")
	}
}

// TestParseBytesMatchesParseValueParity compiles the generated crate and checks
// 0-diff parity between parse_<type>_bytes and parse_<type>(from_slice(bytes))
// across valid, invalid, strict, lenient, default, duplicate-key, and malformed
// JSON inputs.
func TestParseBytesMatchesParseValueParity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo test in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping compiled parse_bytes parity check")
	}
	output, err := Generate(streamParitySchema(), Options{
		SchemaName: "stream-parity",
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	cargoTestGeneratedCrate(
		t,
		cargoPath,
		output,
		t.TempDir(),
		"stream_parity",
		strings.ReplaceAll(streamParityTest, "TYPES_CRATE", crate),
	)
}

const streamParityTest = `use serde_json::Value;
use superschematic_schema_runtime::{ParseError, UnknownFields};
use TYPES_CRATE::validators;

#[derive(Debug, PartialEq)]
enum Outcome<T> {
    Ok(T),
    NotAnObject,
    UnknownFields(Vec<String>),
    Invalid(String),
    Decode,
}

fn classify<T>(res: Result<T, ParseError>) -> Outcome<T> {
    match res {
        Ok(v) => Outcome::Ok(v),
        Err(ParseError::NotAnObject) => Outcome::NotAnObject,
        Err(ParseError::UnknownFields(k)) => Outcome::UnknownFields(k),
        Err(ParseError::Invalid(e)) => Outcome::Invalid(serde_json::to_string(&e).unwrap()),
        Err(ParseError::Decode(_)) => Outcome::Decode,
    }
}

fn check_parity<T: std::fmt::Debug + PartialEq>(
    label: &str,
    raw: &str,
    policy: UnknownFields,
    parse_val: fn(Value, UnknownFields) -> Result<T, ParseError>,
    parse_bytes: fn(&[u8], UnknownFields) -> Result<T, ParseError>,
) {
    let want = classify(
        serde_json::from_slice::<Value>(raw.as_bytes())
            .map_err(ParseError::Decode)
            .and_then(|v| parse_val(v, policy)),
    );
    let got = classify(parse_bytes(raw.as_bytes(), policy));
    assert_eq!(got, want, "parity mismatch for {label} ({policy:?}): {raw}");
}

#[test]
fn flat_event_zero_dom_parity() {
    let cases = [
        ("full valid", r#"{"title":"hello","count":4,"score":42.5,"active":false,"tier":"pro","handle":"alice","tags":["a","bb"],"tiers":["free","pro"]}"#),
        ("defaults filled when missing", r#"{"title":"hi"}"#),
        ("defaults replace null when non-strict", r#"{"title":"hi","count":null,"active":null,"tier":null,"score":null,"handle":null,"tags":null}"#),
        ("duplicate keys last wins", r#"{"title":123,"title":"ok","count":"bad","count":5,"extra":1,"extra":2}"#),
        ("missing required & wrong types", r#"{"count":"x","score":"y","active":"z","tier":99,"handle":"Admin","tags":"not-arr","tiers":["gold",null,1]}"#),
        ("range and length violations", r#"{"title":"ok","count":99,"score":150,"handle":"x","tags":["toolong","a","b","c"]}"#),
        ("list null element", r#"{"title":"ok","tags":["ok",null]}"#),
        ("float integer literal 2.0 on i64 passes validation then fails decode", r#"{"title":"ok","count":2.0}"#),
        ("float non-integer 2.5 fails validation", r#"{"title":"ok","count":2.5}"#),
        ("unknown keys", r#"{"title":"ok","z":1,"a":2}"#),
        ("non-object array", r#"[1,2,3]"#),
        ("non-object null", r#"null"#),
        ("non-object int", r#"42"#),
        ("malformed json", r#"{"title":"ok""#),
        ("trailing garbage", r#"{"title":"ok"} 123"#),
    ];
    for (label, raw) in cases {
        check_parity(label, raw, UnknownFields::Allow, validators::parse_flat_event, validators::parse_flat_event_bytes);
        check_parity(label, raw, UnknownFields::Refuse, validators::parse_flat_event, validators::parse_flat_event_bytes);
    }
}

#[test]
fn strict_settings_zero_dom_parity() {
    let cases = [
        ("valid with defaults", r#"{"name":"app"}"#),
        ("strict null does not trigger default", r#"{"name":"app","port":null,"tier":null}"#),
        ("strict unknown field", r#"{"name":"app","extra":1,"extra":2,"other":3}"#),
        ("bad handle reserved", r#"{"name":"app","handle":"Admin"}"#),
        ("not object", r#""text""#),
    ];
    for (label, raw) in cases {
        check_parity(label, raw, UnknownFields::Allow, validators::parse_settings, validators::parse_settings_bytes);
        check_parity(label, raw, UnknownFields::Refuse, validators::parse_settings, validators::parse_settings_bytes);
    }
}

#[test]
fn lenient_event_zero_dom_parity() {
    let cases = [
        ("drops unknown under refuse", r#"{"name":"ok","extra":{"nested":[1,2]},"z":true}"#),
        ("missing required", r#"{"extra":1}"#),
        ("null tier gets default", r#"{"name":"ok","tier":null}"#),
    ];
    for (label, raw) in cases {
        check_parity(label, raw, UnknownFields::Allow, validators::parse_lenient_event, validators::parse_lenient_event_bytes);
        check_parity(label, raw, UnknownFields::Refuse, validators::parse_lenient_event, validators::parse_lenient_event_bytes);
    }
}
`
