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
	defEmptyMap := "{}"
	defCard, defBank := "card", "bank"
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
	schema.Types["OrderItem"] = &ir.TypeDef{
		Name: "OrderItem",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "sku", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ValidateMaxLength: &maxTagLen},
			{Name: "qty", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
			{Name: "note", TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "tier", TypeRef: ir.TypeRef{Name: "Tier"}, Default: &defTier},
		},
	}
	schema.Types["OrderEnvelope"] = &ir.TypeDef{
		Name: "OrderEnvelope",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "primary", TypeRef: ir.TypeRef{Name: "OrderItem"}, Required: true},
			{Name: "backup", TypeRef: ir.TypeRef{Name: "OrderItem"}},
			{Name: "items", TypeRef: ir.TypeRef{Name: "OrderItem", IsArray: true}, Required: true, ValidateListMin: &minTags},
			{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}, Required: true},
			{Name: "counts", TypeRef: ir.TypeRef{Name: "Generic.Int64", IsMap: true}, Required: true, Default: &defEmptyMap, OmitEmpty: true, OrderedKeys: true},
			{Name: "byKey", TypeRef: ir.TypeRef{Name: "OrderItem", IsMap: true}},
		},
	}
	schema.Types["StrictEnvelope"] = &ir.TypeDef{
		Name:              "StrictEnvelope",
		Role:              ir.RoleEmbeddedStruct,
		StrictJSON:        true,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "settings", TypeRef: ir.TypeRef{Name: "Settings"}, Required: true},
			{Name: "extra", TypeRef: ir.TypeRef{Name: "Settings", IsMap: true}},
		},
	}
	schema.Types["CardPayment"] = &ir.TypeDef{
		Name: "CardPayment",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &defCard},
			{Name: "last4", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ValidateMaxLength: &maxTagLen},
			{Name: "item", TypeRef: ir.TypeRef{Name: "OrderItem"}},
		},
	}
	schema.Types["BankPayment"] = &ir.TypeDef{
		Name: "BankPayment",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &defBank},
			{Name: "iban", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Unions["PaymentChoice"] = &ir.UnionDef{
		Name:  "PaymentChoice",
		Types: []string{"CardPayment", "BankPayment"},
	}
	return schema
}

// TestParseBytesUsesZeroDomStreaming verifies that eligible flat, nested
// struct, map, strict-nested, and discriminated union types emit single-pass
// zero-DOM streaming parsers instead of falling back to serde_json::Value.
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
	for _, wantStream := range []string{
		"Settings",
		"FlatEvent",
		"LenientEvent",
		"OrderItem",
		"OrderEnvelope",
		"StrictEnvelope",
		"CardPayment",
		"BankPayment",
	} {
		if byName[wantStream].Stream == nil {
			t.Errorf("%s should use zero-DOM streaming parse_bytes, got fallback", wantStream)
		}
	}
	// Account has a recursive self-reference + 2D grid, so it stays on DOM fallback.
	if byName["Account"].Stream != nil {
		t.Errorf("Account (recursive self + 2D grid) should use fallback parse_bytes")
	}
	written := writtenCrate(t, output)
	validators := written["validators.rs"]
	if !strings.Contains(validators, `rt::stream::find_discriminator_str(bytes, "kind")`) {
		t.Errorf("discriminated union PaymentChoice should stream discriminator directly:\n%s", validators)
	}
}

// TestParseBytesMatchesParseValueParity compiles the generated crate and checks
// 0-diff parity between parse_<type>_bytes and parse_<type>(from_slice(bytes))
// across valid, invalid, strict, lenient, nested-struct, map, discriminated
// union, default, duplicate-key, and malformed JSON inputs.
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

#[test]
fn nested_structs_and_maps_zero_dom_parity() {
    let cases = [
        (
            "full nested valid with maps and defaults",
            r#"{"primary":{"sku":"TEA1","qty":2},"backup":{"sku":"TEA2","qty":1,"note":"gift","tier":null},"items":[{"sku":"A1","qty":3}],"labels":{"env":"prod","region":"us"},"counts":{"b":2,"a":1},"byKey":{"k1":{"sku":"K1","qty":5},"k2":null}}"#,
        ),
        (
            "omitEmpty map absent defaults to empty BTreeMap",
            r#"{"primary":{"sku":"TEA1","qty":2},"items":[{"sku":"A1","qty":3}],"labels":{}}"#,
        ),
        (
            "nested field errors across single, list, and map",
            r#"{"primary":{"sku":"TOOLONG123","qty":99},"backup":"not-obj","items":[{"sku":"OK","qty":1},null,123,{"sku":"BADSKU99","qty":-1}],"labels":{"ok":"x","bad":123},"counts":{"bad":99,"nullv":null},"byKey":{"bad":"nope","invalid":{"sku":"X","qty":99}}}"#,
        ),
        (
            "wrong type on required and optional maps",
            r#"{"primary":{"sku":"A","qty":1},"items":[{"sku":"A","qty":1}],"labels":"nope","counts":"nope","byKey":[1,2]}"#,
        ),
        (
            "wrong type on optional map alone fails decode identically",
            r#"{"primary":{"sku":"A","qty":1},"items":[{"sku":"A","qty":1}],"labels":{},"byKey":123}"#,
        ),
        (
            "duplicate map keys last wins",
            r#"{"primary":{"sku":"A","qty":1},"items":[{"sku":"A","qty":1}],"labels":{"k":1,"k":"ok"},"counts":{"x":99,"x":3}}"#,
        ),
    ];
    for (label, raw) in cases {
        check_parity(label, raw, UnknownFields::Allow, validators::parse_order_envelope, validators::parse_order_envelope_bytes);
        check_parity(label, raw, UnknownFields::Refuse, validators::parse_order_envelope, validators::parse_order_envelope_bytes);
    }
}

#[test]
fn strict_nested_zero_dom_parity() {
    let cases = [
        ("valid strict nested", r#"{"settings":{"name":"app","port":80,"tier":"free"},"extra":{"a":{"name":"sub"}}}"#),
        ("strict nested missing required", r#"{"settings":{"port":80}}"#),
        ("strict nested unknown key", r#"{"settings":{"name":"app","oops":1}}"#),
        ("strict nested wrong type", r#"{"settings":123,"extra":"not-map"}"#),
        ("strict nested map wrong value", r#"{"settings":{"name":"app"},"extra":{"a":123,"b":null}}"#),
    ];
    for (label, raw) in cases {
        check_parity(label, raw, UnknownFields::Allow, validators::parse_strict_envelope, validators::parse_strict_envelope_bytes);
        check_parity(label, raw, UnknownFields::Refuse, validators::parse_strict_envelope, validators::parse_strict_envelope_bytes);
    }
}

#[test]
fn discriminated_union_zero_dom_parity() {
    let cases = [
        ("card valid with nested item", r#"{"last4":"4242","kind":"card","item":{"sku":"S1","qty":2}}"#),
        ("bank valid with extra unknown keys tolerated", r#"{"kind":"bank","iban":"DE89370400440532013000","extra":true}"#),
        ("card validation error", r#"{"kind":"card","last4":"123456789","item":{"sku":"S1","qty":99}}"#),
        ("card wrong field type rejected by reads_type", r#"{"kind":"card","last4":123}"#),
        ("card missing required rejected by reads_type", r#"{"kind":"card"}"#),
        ("unknown discriminator", r#"{"kind":"crypto","addr":"0x1"}"#),
        ("missing discriminator", r#"{"last4":"4242"}"#),
        ("non-string discriminator", r#"{"kind":123}"#),
        ("duplicate discriminator last wins", r#"{"kind":"card","kind":"bank","iban":"GB123"}"#),
        ("non-object array", r#"[1,2]"#),
        ("malformed json", r#"{"kind":"card""#),
    ];
    for (label, raw) in cases {
        check_parity(label, raw, UnknownFields::Allow, validators::parse_payment_choice, validators::parse_payment_choice_bytes);
        check_parity(label, raw, UnknownFields::Refuse, validators::parse_payment_choice, validators::parse_payment_choice_bytes);
    }
}
`
