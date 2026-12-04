package typegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// feedUnionSchema declares Feed, a union its kind discriminates, whose
// members hold a Network.Url (LinkFeed and MirrorFeed, which read the same
// payloads), a Generic.Int64 (CountFeed) and an Identity.Slug, a scalar
// with a pattern (CodeFeed); Target, a union with no discriminator whose
// first member holds a Network.Url; and Subscription, which holds a Feed
// and a list of them. The scalars are the core catalog's.
func feedUnionSchema(t *testing.T) *ir.Schema {
	t.Helper()
	schema := ir.NewSchema("feed-unions", ir.SchemaKindGeneral)
	for _, name := range []string{"Network.Url", "Generic.Int64", "Identity.Slug"} {
		schema.Scalars[name] = &ir.ScalarDef{Name: name}
	}
	if err := loader.HydrateScalars(schema, registry.CoreScalars()); err != nil {
		t.Fatal(err)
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
	schema.Types["CodeFeed"] = &ir.TypeDef{Name: "CodeFeed", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		kind("code"),
		{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true},
	}}
	schema.Unions["Feed"] = &ir.UnionDef{Name: "Feed", Types: []string{"LinkFeed", "MirrorFeed", "CountFeed", "CodeFeed"}}
	schema.Types["Subscription"] = &ir.TypeDef{Name: "Subscription", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "feed", TypeRef: ir.TypeRef{Name: "Feed"}, Required: true},
		{Name: "feeds", TypeRef: ir.TypeRef{Name: "Feed", IsArray: true}},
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

// generateFeedUnions generates feedUnionSchema with go.tagged_union_decode
// set to value ("" leaves it out) and returns the output and its unions.go.
func generateFeedUnions(t *testing.T, value string) (*ModuleOutput, string) {
	t.Helper()
	n := naming.Default()
	n.Go.TaggedUnionDecode = value
	output, err := Generate(feedUnionSchema(t), Options{
		SchemaName: "feed-unions",
		ModulePath: "example.com/schemas/types/go/feed-unions",
		Naming:     n,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	unions, err := os.ReadFile(filepath.Join(dir, "unions.go"))
	if err != nil {
		t.Fatal(err)
	}
	return output, string(unions)
}

// TestGoDiscriminatedUnionDecodeDefaultsToTheStructuralPick: with
// go.tagged_union_decode left out, or "structural" written out, Feed's
// UnmarshalJSON picks its member by the structural predicate, as the other
// languages' unions do, and the two render the same unions.go. Run, a
// member holding a relative URL, an integer past 2^53 or a code its slug
// pattern refuses, which decodes on its own, reads as no member of Feed.
func TestGoDiscriminatedUnionDecodeDefaultsToTheStructuralPick(t *testing.T) {
	output, unions := generateFeedUnions(t, "")
	if !strings.Contains(unions, `switch unionPickMember("Feed", payload) {`) || strings.Contains(unions, `switch payload["kind"] {`) {
		t.Fatalf("by default Feed's UnmarshalJSON does not pick its member by the structural predicate:\n%s", unions)
	}
	if _, written := generateFeedUnions(t, naming.GoTaggedUnionStructural); written != unions {
		t.Error(`go.tagged_union_decode = "structural" written out renders another unions.go than the default`)
	}
	runGeneratedModuleTest(t, output, "structural_union", structuralFeedTest)
}

// TestGoDiscriminatedUnionDecodesTheMemberItsTagNames pins Feed's
// UnmarshalJSON under go.tagged_union_decode = "tag": the member its
// discriminator names, decoded with json.Unmarshal into the member's type.
// Run, a relative URL, an integer past 2^53 and a code its slug pattern
// refuses decode through Feed, and through a Subscription and its strict
// decoder, as through the member alone; Validate still refuses each with
// the member's errors; a discriminator that is absent, not a string or
// names no member keeps the error; and Target, which has no discriminator,
// still picks by the structural predicate.
func TestGoDiscriminatedUnionDecodesTheMemberItsTagNames(t *testing.T) {
	output, unions := generateFeedUnions(t, naming.GoTaggedUnionTag)
	for _, want := range []string{
		`switch payload["kind"] {`,
		"case \"mirror\":\n\t\tvar member MirrorFeed\n\t\tif err := json.Unmarshal(data, &member); err != nil {",
		`return fmt.Errorf("decode Feed union: no member reads the payload, whose %s is %v", "kind", payload["kind"])`,
		`switch unionPickMember("Target", payload) {`,
	} {
		if !strings.Contains(unions, want) {
			t.Fatalf("unions.go lacks %q:\n%s", want, unions)
		}
	}
	if strings.Contains(unions, `switch unionPickMember("Feed", payload) {`) {
		t.Fatalf("Feed's UnmarshalJSON picks its member by the structural predicate:\n%s", unions)
	}
	runGeneratedModuleTest(t, output, "tagged_union", taggedFeedTest)
}

// feedTestHelpers decode a Feed through its wrapper and through a member.
const feedTestHelpers = `package types

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The payloads whose member decodes on its own but holds a value its
// scalar's rules refuse, by the member and the field that holds it.
var broken = []struct{ payload, field string; member any }{
	{` + "`" + `{"kind":"link","href":"/feeds/latest"}` + "`" + `, "href", &LinkFeed{}},
	{` + "`" + `{"kind":"count","start":9223372036854775807}` + "`" + `, "start", &CountFeed{}},
	{` + "`" + `{"kind":"code","code":"PA-RT-001"}` + "`" + `, "code", &CodeFeed{}},
}

func decodeFeed(payload string) (Feed, error) {
	var w FeedWrapper
	err := json.Unmarshal([]byte(payload), &w)
	return w.Value, err
}

func alone(t *testing.T, payload string, member any) any {
	t.Helper()
	if err := json.Unmarshal([]byte(payload), member); err != nil {
		t.Fatalf("decode %s on its own: %v", payload, err)
	}
	return reflect.ValueOf(member).Elem().Interface()
}
`

const structuralFeedTest = feedTestHelpers + `
func TestTheStructuralPickRefusesWhatTheMemberDecodes(t *testing.T) {
	for _, c := range broken {
		alone(t, c.payload, c.member)
		value, err := decodeFeed(c.payload)
		if err == nil || !strings.Contains(err.Error(), "decode Feed union: no member reads the payload, whose kind is") {
			t.Fatalf("%s: decoded as %T, err %v; want no member", c.payload, value, err)
		}
	}
	if value, err := decodeFeed(` + "`" + `{"kind":"link","href":"https://example.com/a"}` + "`" + `); err != nil {
		t.Fatal(err)
	} else if _, ok := value.(LinkFeed); !ok {
		t.Fatalf("decoded as %T", value)
	}
	if _, err := decodeFeed(` + "`" + `{"kind":"poll"}` + "`" + `); err == nil || err.Error() != "decode Feed union: no member reads the payload, whose kind is poll" {
		t.Fatalf("unknown tag: %v", err)
	}
}
`

const taggedFeedTest = feedTestHelpers + `
func TestAMemberDecodesThroughTheUnionAsOnItsOwn(t *testing.T) {
	for _, c := range broken {
		want := alone(t, c.payload, c.member)
		got, err := decodeFeed(c.payload)
		if err != nil {
			t.Fatalf("decode %s through Feed: %v", c.payload, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: through Feed %#v, on its own %#v", c.payload, got, want)
		}
		// Validate refuses it with the member's error at its field.
		errs := (FeedWrapper{Value: got}).Validate()
		if len(errs.GetFieldErrors(c.field)) == 0 {
			t.Fatalf("%s: Validate = %v, want an error at %s", c.payload, errs, c.field)
		}
		// A type that holds the union decodes it the same way, and its
		// Validate refuses it under the field's path.
		var sub Subscription
		if err := json.Unmarshal([]byte(` + "`" + `{"feed":` + "`" + `+c.payload+` + "`" + `,"feeds":[` + "`" + `+c.payload+` + "`" + `]}` + "`" + `), &sub); err != nil {
			t.Fatalf("decode Subscription holding %s: %v", c.payload, err)
		}
		if !reflect.DeepEqual(sub.Feed, want) || len(sub.Feeds) != 1 || !reflect.DeepEqual(sub.Feeds[0], want) {
			t.Fatalf("Subscription holding %s: %#v", c.payload, sub)
		}
		errs = sub.Validate()
		if len(errs.GetNestedErrors("feed").GetFieldErrors(c.field)) == 0 || len(errs.GetNestedErrors("feeds[0]").GetFieldErrors(c.field)) == 0 {
			t.Fatalf("Subscription holding %s: Validate = %v", c.payload, errs)
		}
	}
	// The strict decoder picks the same member.
	var strict Subscription
	if err := strict.FromMapStrict(map[string]any{"feed": map[string]any{"kind": "link", "href": "/feeds/latest"}}); err != nil {
		t.Fatalf("strict decode: %v", err)
	}
	if link, ok := strict.Feed.(LinkFeed); !ok || string(link.Href) != "/feeds/latest" {
		t.Fatalf("strict decode: %#v", strict.Feed)
	}
	if errs := strict.Validate(); len(errs.GetNestedErrors("feed").GetFieldErrors("href")) == 0 {
		t.Fatalf("strict decode: Validate = %v", errs)
	}
}

func TestTheMemberIsTheOneTheTagNames(t *testing.T) {
	// LinkFeed and MirrorFeed read the same payload; the tag names the member.
	for payload, want := range map[string]string{
		` + "`" + `{"kind":"mirror","href":"/mirror"}` + "`" + `: "types.MirrorFeed",
		` + "`" + `{"kind":"link","href":"/link"}` + "`" + `: "types.LinkFeed",
		` + "`" + `{"kind":"count"}` + "`" + `: "types.CountFeed",
	} {
		got, err := decodeFeed(payload)
		if err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		if name := reflect.TypeOf(got).String(); name != want {
			t.Fatalf("%s: decoded as %s, want %s", payload, name, want)
		}
	}
	for _, payload := range []string{
		` + "`" + `{"kind":"link","href":"https://example.com/feeds/latest"}` + "`" + `,
		` + "`" + `{"kind":"count","start":9007199254740991}` + "`" + `,
		` + "`" + `{"kind":"code","code":"pa-rt-001"}` + "`" + `,
	} {
		got, err := decodeFeed(payload)
		if err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		if errs := (FeedWrapper{Value: got}).Validate(); errs.HasErrors() {
			t.Fatalf("%s: Validate = %v", payload, errs)
		}
	}
}

func TestAPayloadWhoseTagNamesNoMemberIsRefused(t *testing.T) {
	for payload, want := range map[string]string{
		` + "`" + `{"kind":"poll","href":"/x"}` + "`" + `: "decode Feed union: no member reads the payload, whose kind is poll",
		` + "`" + `{"href":"/x"}` + "`" + `: "decode Feed union: no member reads the payload, whose kind is <nil>",
		` + "`" + `{"kind":7,"href":"/x"}` + "`" + `: "decode Feed union: no member reads the payload, whose kind is 7",
		` + "`" + `null` + "`" + `: "decode Feed union: expected object payload",
	} {
		got, err := decodeFeed(payload)
		if err == nil || err.Error() != want {
			t.Fatalf("%s: decoded as %T, err %v; want %q", payload, got, err, want)
		}
	}
	if got, err := decodeFeed(` + "`" + `["link","/x"]` + "`" + `); err == nil || !strings.HasPrefix(err.Error(), "decode Feed union: json: cannot unmarshal array") {
		t.Fatalf("an array: decoded as %T, err %v", got, err)
	}
}

func TestAMemberBodyOfTheWrongShapeGivesTheMembersError(t *testing.T) {
	for payload, member := range map[string]any{
		` + "`" + `{"kind":"link","href":"/x","options":"fast"}` + "`" + `: &LinkFeed{},
		` + "`" + `{"kind":"link","href":5}` + "`" + `: &LinkFeed{},
		` + "`" + `{"kind":"count","start":"many"}` + "`" + `: &CountFeed{},
	} {
		_, err := decodeFeed(payload)
		memberErr := json.Unmarshal([]byte(payload), member)
		if err == nil || memberErr == nil {
			t.Fatalf("%s: union err %v, member err %v; want both", payload, err, memberErr)
		}
		name := reflect.TypeOf(member).Elem().Name()
		if want := "decode Feed union as " + name + ": " + memberErr.Error(); err.Error() != want {
			t.Fatalf("%s: err %q, want %q", payload, err, want)
		}
	}
}

func TestAnUntaggedUnionPicksByTheStructuralPredicate(t *testing.T) {
	var w TargetWrapper
	if err := json.Unmarshal([]byte(` + "`" + `{"href":"https://example.com/a"}` + "`" + `), &w); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.Value.(UrlTarget); !ok {
		t.Fatalf("decoded as %T", w.Value)
	}
	if err := json.Unmarshal([]byte(` + "`" + `{"note":"n"}` + "`" + `), &w); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.Value.(NoteTarget); !ok {
		t.Fatalf("decoded as %T", w.Value)
	}
	// The predicate holds a Network.Url field to the scalar's rules, so no
	// member reads a relative URL.
	err := json.Unmarshal([]byte(` + "`" + `{"href":"/a"}` + "`" + `), &w)
	if err == nil || err.Error() != "decode Target union: no member reads the payload" {
		t.Fatalf("relative URL: %v", err)
	}
}
`
