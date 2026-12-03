package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// feedUnionSchema declares Feed, a union its kind discriminates, whose
// members hold a Network.Url and a Generic.Int64; Target, a union with no
// discriminator whose first member holds a Network.Url; and Subscription,
// which holds a Feed. The two scalars are the catalog's, as fixture-general
// loads them.
func feedUnionSchema(t *testing.T) *ir.Schema {
	t.Helper()
	general, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-general"))
	if err != nil {
		t.Fatal(err)
	}
	schema := ir.NewSchema("feed-unions", ir.SchemaKindGeneral)
	for _, name := range []string{"Network.Url", "Generic.Int64"} {
		if general.Scalars[name] == nil {
			t.Fatalf("fixture-general does not use %s", name)
		}
		schema.Scalars[name] = general.Scalars[name]
	}
	kind := func(tag string) *ir.FieldDef {
		return &ir.FieldDef{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &tag}
	}
	schema.Types["FeedOptions"] = &ir.TypeDef{Name: "FeedOptions", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Types["LinkFeed"] = &ir.TypeDef{Name: "LinkFeed", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		kind("link"),
		{Name: "href", TypeRef: ir.TypeRef{Name: "Network.Url"}, Required: true},
		{Name: "options", TypeRef: ir.TypeRef{Name: "FeedOptions"}},
	}}
	schema.Types["MirrorFeed"] = &ir.TypeDef{Name: "MirrorFeed", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		kind("mirror"),
		{Name: "href", TypeRef: ir.TypeRef{Name: "Network.Url"}, Required: true},
	}}
	schema.Types["CountFeed"] = &ir.TypeDef{Name: "CountFeed", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		kind("count"),
		{Name: "start", TypeRef: ir.TypeRef{Name: "Generic.Int64"}},
	}}
	schema.Unions["Feed"] = &ir.UnionDef{Name: "Feed", Types: []string{"LinkFeed", "MirrorFeed", "CountFeed"}}
	schema.Types["Subscription"] = &ir.TypeDef{Name: "Subscription", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "feed", TypeRef: ir.TypeRef{Name: "Feed"}, Required: true},
	}}
	schema.Types["UrlTarget"] = &ir.TypeDef{Name: "UrlTarget", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "href", TypeRef: ir.TypeRef{Name: "Network.Url"}, Required: true},
	}}
	schema.Types["NoteTarget"] = &ir.TypeDef{Name: "NoteTarget", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Unions["Target"] = &ir.UnionDef{Name: "Target", Types: []string{"UrlTarget", "NoteTarget"}}
	return schema
}

// tagDecode is a naming with validate() on and rust.tagged_union_decode
// set to value.
func tagDecode(value string) naming.Naming {
	n := rustTable(naming.RustOff, naming.RustOn)
	n.Rust.TaggedUnionDecode = value
	return n
}

// TestDiscriminatedUnionDecodeDefaultsToTheStructuralPick: with
// rust.tagged_union_decode left out, or "structural" written out, a
// discriminated union's Deserialize and the validators' pick of its member
// go through the structural predicate, as the other languages' unions do,
// and the two render the same files.
func TestDiscriminatedUnionDecodeDefaultsToTheStructuralPick(t *testing.T) {
	render := func(n naming.Naming) (unions, validators string) {
		t.Helper()
		output, err := Generate(feedUnionSchema(t), Options{SchemaName: "feed-unions", Naming: n, Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		return generatedFile(t, output, "unions.tmpl"), generatedFile(t, output, "validators.tmpl")
	}
	unions, validators := render(rustTable(naming.RustOff, naming.RustOn))
	if !strings.Contains(unions, `match crate::validators::pick_union_member("Feed", &value) {`) || strings.Contains(unions, `let tag = value.get("kind")`) {
		t.Fatalf("by default Feed's Deserialize does not pick its member by the structural predicate:\n%s", unions)
	}
	if !strings.Contains(validators, `pick_union_member("Feed", value)`) || strings.Contains(validators, `Some("count") => prepare_count_feed,`) {
		t.Fatalf("by default validate_feed does not pick its member by the structural predicate:\n%s", validators)
	}
	writtenUnions, writtenValidators := render(tagDecode(naming.RustTaggedUnionStructural))
	if writtenUnions != unions || writtenValidators != validators {
		t.Error(`tagged_union_decode = "structural" written out renders other files than the default`)
	}
}

// TestDiscriminatedUnionDecodesTheMemberItsTagNames pins the Deserialize of
// a discriminated union under rust.tagged_union_decode = "tag": the member
// its discriminator names, decoded with the member's types, as the member
// decodes on its own. A relative URL in a Network.Url field and i64::MAX in
// a Generic.Int64 field decode through the union as through the member; the
// scalars' rules are the validators', which still refuse both.
func TestDiscriminatedUnionDecodesTheMemberItsTagNames(t *testing.T) {
	output, err := Generate(feedUnionSchema(t), Options{
		SchemaName: "feed-unions",
		Naming:     tagDecode(naming.RustTaggedUnionTag),
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	unions := generatedFile(t, output, "unions.tmpl")
	for _, want := range []string{
		`let tag = value.get("kind").and_then(serde_json::Value::as_str);`,
		`Some("mirror") => serde_json::from_value::<MirrorFeed>(value)`,
	} {
		if !strings.Contains(unions, want) {
			t.Fatalf("unions.rs lacks %q:\n%s", want, unions)
		}
	}
	if strings.Contains(unions, `pick_union_member("Feed"`) {
		t.Fatalf("Feed's Deserialize picks its member by the structural predicate:\n%s", unions)
	}
	if !strings.Contains(unions, `pick_union_member("Target"`) {
		t.Fatalf("Target's Deserialize no longer picks its member by the structural predicate:\n%s", unions)
	}
	validators := generatedFile(t, output, "validators.tmpl")
	if !strings.Contains(validators, `Some("count") => prepare_count_feed,`) || strings.Contains(validators, `pick_union_member("Feed"`) {
		t.Fatalf("validate_feed does not pick the member Feed's tag names:\n%s", validators)
	}

	if testing.Short() {
		t.Skip("skipping cargo test in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping compiled discriminated union check")
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = t.TempDir()
	}
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	cargoTestGeneratedCrate(t, cargoPath, output, target, "discriminated_union",
		strings.ReplaceAll(discriminatedUnionTest, "TYPES_CRATE", crate))
}

// generatedFile is the text output renders from template.
func generatedFile(t *testing.T, output *ModuleOutput, template string) string {
	t.Helper()
	outDir := t.TempDir()
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	name := strings.TrimSuffix(template, ".tmpl") + ".rs"
	text, err := os.ReadFile(filepath.Join(outDir, "src", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

const discriminatedUnionTest = `use serde_json::{json, Value};
use superschematic_schema_runtime::{ParseError, UnknownFields};
use TYPES_CRATE::{validators, CountFeed, Feed, LinkFeed, MirrorFeed, Subscription, Target};

fn feed(value: Value) -> Feed {
    serde_json::from_value(value.clone()).unwrap_or_else(|err| panic!("decode {value}: {err}"))
}

fn refusal(value: Value) -> String {
    let from_value = serde_json::from_value::<Feed>(value.clone()).unwrap_err().to_string();
    let from_str = serde_json::from_str::<Feed>(&value.to_string()).unwrap_err().to_string();
    assert!(from_str.starts_with(&from_value), "{from_str} / {from_value}");
    from_value
}

#[test]
fn a_member_decodes_through_the_union_as_on_its_own() {
    let link = json!({"kind": "link", "href": "/feeds/latest"});
    let alone: LinkFeed = serde_json::from_value(link.clone()).expect("decode LinkFeed");
    assert_eq!(alone.href, "/feeds/latest");
    assert_eq!(feed(link.clone()), Feed::LinkFeed(alone.clone()));
    assert_eq!(serde_json::from_str::<Feed>(&link.to_string()).unwrap(), Feed::LinkFeed(alone));

    let count = json!({"kind": "count", "start": i64::MAX});
    let alone: CountFeed = serde_json::from_value(count.clone()).expect("decode CountFeed");
    assert_eq!(alone.start, Some(i64::MAX));
    assert_eq!(feed(count.clone()), Feed::CountFeed(alone.clone()));
    assert_eq!(serde_json::from_str::<Feed>(&count.to_string()).unwrap(), Feed::CountFeed(alone));

    let held: Subscription = serde_json::from_value(json!({"feed": {"kind": "count", "start": i64::MIN}})).expect("decode Subscription");
    assert!(matches!(held.feed, Feed::CountFeed(CountFeed { start: Some(i64::MIN), .. })), "{held:?}");
}

#[test]
fn the_member_is_the_one_the_tag_names() {
    // LinkFeed and MirrorFeed read the same payload; the tag names the member.
    let mirror = json!({"kind": "mirror", "href": "/mirror"});
    let alone: MirrorFeed = serde_json::from_value(mirror.clone()).unwrap();
    assert_eq!(feed(mirror), Feed::MirrorFeed(alone));
    assert!(matches!(feed(json!({"kind": "link", "href": "/link"})), Feed::LinkFeed(_)));
    assert!(matches!(feed(json!({"kind": "count"})), Feed::CountFeed(CountFeed { start: None, .. })));
}

#[test]
fn a_payload_whose_tag_names_no_member_is_refused() {
    let unknown = refusal(json!({"kind": "poll", "href": "/x"}));
    assert_eq!(unknown, r#"no member of Feed reads the payload, whose kind is "poll""#);
    let missing = refusal(json!({"href": "/x"}));
    assert_eq!(missing, "no member of Feed reads the payload, whose kind is null");
    let number = refusal(json!({"kind": 7, "href": "/x"}));
    assert_eq!(number, "no member of Feed reads the payload, whose kind is 7");
    let not_an_object = refusal(json!(["link", "/x"]));
    assert_eq!(not_an_object, "no member of Feed reads the payload, whose kind is null");
}

#[test]
fn a_member_body_of_the_wrong_shape_gives_serde_error() {
    for body in [
        json!({"kind": "link", "href": "/x", "options": "fast"}),
        json!({"kind": "link", "href": 5}),
        json!({"kind": "link"}),
        json!({"kind": "count", "start": "many"}),
    ] {
        let union = refusal(body.clone());
        assert!(!union.contains("no member of"), "{union}");
        let member = match body["kind"].as_str() {
            Some("link") => serde_json::from_value::<LinkFeed>(body.clone()).unwrap_err().to_string(),
            _ => serde_json::from_value::<CountFeed>(body.clone()).unwrap_err().to_string(),
        };
        assert_eq!(union, member, "{body}");
    }
}

fn invalid(result: Result<impl std::fmt::Debug, ParseError>) -> String {
    match result {
        Err(ParseError::Invalid(errors)) => serde_json::to_string(&errors).unwrap(),
        other => panic!("not refused by a validator: {other:?}"),
    }
}

#[test]
fn the_validators_still_refuse_the_scalar_values() {
    let pattern = r#"{"href":[{"validator":"pattern","message":"invalid format"}]}"#;
    let link = json!({"kind": "link", "href": "/feeds/latest"});
    assert_eq!(invalid(validators::parse_feed(link.clone(), UnknownFields::Allow)), pattern);
    assert_eq!(invalid(validators::parse_feed_bytes(link.to_string().as_bytes(), UnknownFields::Allow)), pattern);
    assert_eq!(serde_json::to_string(&validators::validate_feed(&link)).unwrap(), pattern);

    let count = json!({"kind": "count", "start": i64::MAX});
    let range = invalid(validators::parse_feed(count.clone(), UnknownFields::Allow));
    assert!(range.starts_with(r#"{"start":[{"validator":"#), "{range}");
    assert_eq!(invalid(validators::parse_feed_bytes(count.to_string().as_bytes(), UnknownFields::Allow)), range);

    // A type that holds the union validates it as the member its tag names.
    let held = invalid(validators::parse_subscription(json!({"feed": link}), UnknownFields::Allow));
    assert_eq!(held, format!(r#"{{"feed":{pattern}}}"#));
    let held = invalid(validators::parse_subscription(json!({"feed": count}), UnknownFields::Allow));
    assert_eq!(held, format!(r#"{{"feed":{range}}}"#));

    let absolute = json!({"kind": "link", "href": "https://example.com/feeds/latest"});
    assert!(matches!(validators::parse_feed(absolute, UnknownFields::Allow), Ok(Feed::LinkFeed(_))));
    let safe = json!({"kind": "count", "start": 9007199254740991_i64});
    assert!(matches!(validators::parse_feed(safe, UnknownFields::Allow), Ok(Feed::CountFeed(_))));
    let unknown = validators::parse_feed(json!({"kind": "poll"}), UnknownFields::Allow).unwrap_err();
    assert!(matches!(unknown, ParseError::Decode(_)), "{unknown:?}");
}

#[test]
fn an_untagged_union_picks_by_the_structural_predicate() {
    let target = serde_json::from_value::<Target>(json!({"href": "https://example.com/a"})).unwrap();
    assert!(matches!(target, Target::UrlTarget(_)), "{target:?}");
    assert!(matches!(serde_json::from_value::<Target>(json!({"note": "n"})).unwrap(), Target::NoteTarget(_)));
    // The predicate holds a Network.Url field to the scalar's rules, so no
    // member reads a relative URL.
    let err = serde_json::from_value::<Target>(json!({"href": "/a"})).unwrap_err();
    assert_eq!(err.to_string(), "no member of Target reads the payload");
}
`
