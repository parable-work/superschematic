package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// feedUnionsSchema declares Feed, a union its kind discriminates, whose
// members hold a Network.Url (LinkFeed and MirrorFeed), a Generic.Int64
// (CountFeed) and an Identity.Slug, a scalar with a pattern (CodeFeed);
// Target, a union with no discriminator whose first member holds a
// Network.Url; and Subscription, which holds a Feed, a list and a map of
// them and a Target. It is JSON-authored so the real loader runs, and local
// to this test, so no other generator's goldens read it.
const feedUnionsSchema = `{
  "scalars": {
    "Network.Url": { "name": "Network.Url", "languagePrimitive": "string" },
    "Generic.Int64": { "name": "Generic.Int64", "languagePrimitive": "number" },
    "Identity.Slug": { "name": "Identity.Slug", "languagePrimitive": "string" }
  },
  "types": {
    "FeedOptions": {
      "name": "FeedOptions",
      "role": "EmbeddedStruct",
      "fields": [{ "name": "label", "typeRef": { "name": "string" }, "required": true }]
    },
    "LinkFeed": {
      "name": "LinkFeed",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "kind", "typeRef": { "name": "string" }, "required": true, "internalMetadata": true, "default": "link" },
        { "name": "href", "typeRef": { "name": "Network.Url" }, "required": true },
        { "name": "options", "typeRef": { "name": "FeedOptions" } }
      ]
    },
    "MirrorFeed": {
      "name": "MirrorFeed",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "kind", "typeRef": { "name": "string" }, "required": true, "internalMetadata": true, "default": "mirror" },
        { "name": "href", "typeRef": { "name": "Network.Url" }, "required": true }
      ]
    },
    "CountFeed": {
      "name": "CountFeed",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "kind", "typeRef": { "name": "string" }, "required": true, "internalMetadata": true, "default": "count" },
        { "name": "start", "typeRef": { "name": "Generic.Int64" } }
      ]
    },
    "CodeFeed": {
      "name": "CodeFeed",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "kind", "typeRef": { "name": "string" }, "required": true, "internalMetadata": true, "default": "code" },
        { "name": "code", "typeRef": { "name": "Identity.Slug" }, "required": true }
      ]
    },
    "Subscription": {
      "name": "Subscription",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "feed", "typeRef": { "name": "Feed" }, "required": true },
        { "name": "feeds", "typeRef": { "name": "Feed", "isArray": true } },
        { "name": "byName", "typeRef": { "name": "Feed", "isMap": true } },
        { "name": "target", "typeRef": { "name": "Target" } }
      ]
    },
    "UrlTarget": {
      "name": "UrlTarget",
      "role": "EmbeddedStruct",
      "fields": [{ "name": "href", "typeRef": { "name": "Network.Url" }, "required": true }]
    },
    "NoteTarget": {
      "name": "NoteTarget",
      "role": "EmbeddedStruct",
      "fields": [{ "name": "note", "typeRef": { "name": "string" }, "required": true }]
    }
  },
  "unions": {
    "Feed": { "name": "Feed", "types": ["LinkFeed", "MirrorFeed", "CountFeed", "CodeFeed"] },
    "Target": { "name": "Target", "types": ["UrlTarget", "NoteTarget"] }
  }
}`

// The union-keys packages: the feed-unions schema generated under each
// pair of typescript.tagged_union_decode and typescript.unknown_union_member
// values, each a package of its own, named for its mode.
var unionKeysModes = []struct {
	name            string
	tagged, unknown string
}{
	{"feed-unions-default", "", ""},
	{"feed-unions-tag", naming.TypeScriptTaggedUnionTag, ""},
	{"feed-unions-pass", "", naming.TypeScriptUnknownUnionMemberPassThrough},
	{"feed-unions-tag-pass", naming.TypeScriptTaggedUnionTag, naming.TypeScriptUnknownUnionMemberPassThrough},
}

// loadFeedUnions stages the feed-unions schema as a service named name and
// loads it.
func loadFeedUnions(t *testing.T, name string) *ir.Schema {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	files := map[string]string{
		"schema.config.json":    `{ "name": "` + name + `", "kind": "General", "outputs": { "types": { "typescript": { "enabled": true } } } }`,
		"src/feeds.schema.json": feedUnionsSchema,
	}
	for rel, contents := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return schema
}

// unionKeysNaming is the naming file with the two keys set; "" leaves a
// key out.
func unionKeysNaming(tagged, unknown string) naming.Naming {
	n := naming.Default()
	n.TypeScript.TaggedUnionDecode = tagged
	n.TypeScript.UnknownUnionMember = unknown
	return n
}

// renderFeedUnions returns validators/unions.ts of the feed-unions schema
// under n.
func renderFeedUnions(t *testing.T, n naming.Naming) string {
	t.Helper()
	output, err := Generate(loadFeedUnions(t, "feed-unions"), Options{
		SchemaName: "feed-unions",
		Naming:     n,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(outDir, "validators", "unions.ts"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestUnionKeysRendering pins what the two keys change in
// validators/unions.ts. Left out, or written out at their defaults, they
// render the same file, whose Feed functions pick by the structural
// predicate and throw for a value no member reads. "tag" makes Feed's
// functions read the member its kind names (FeedTags) and leaves Target,
// which has no discriminator, on the predicate. "pass_through" makes
// parseFeedFromJSON return a value no member reads as it is, and
// validateFeed refuse it.
func TestUnionKeysRendering(t *testing.T) {
	defaults := renderFeedUnions(t, naming.Default())
	if written := renderFeedUnions(t, unionKeysNaming(naming.TypeScriptTaggedUnionStructural, naming.TypeScriptUnknownUnionMemberThrow)); written != defaults {
		t.Error("the union keys written out at their defaults render another validators/unions.ts than the defaults")
	}
	for _, unwanted := range []string{"FeedTags", "noMemberReads", "return input as Feed;"} {
		if strings.Contains(defaults, unwanted) {
			t.Errorf("by default validators/unions.ts holds %q:\n%s", unwanted, defaults)
		}
	}
	for _, tc := range []struct {
		name            string
		tagged, unknown string
		wants, unwanted []string
	}{
		{"tag", naming.TypeScriptTaggedUnionTag, "", []string{
			"const FeedTags: ReadonlyMap<unknown, number> = new Map<unknown, number>([",
			`  ["code", 3],`,
			"  const index = FeedTags.get(payload[\"kind\"]) ?? -1;\n  if (index < 0) {",
			"    const index = FeedTags.get(payload[\"kind\"]) ?? -1;\n    return index < 0 ? true :",
			`const index = withPicks(() => pickUnionMember("Target", payload));`,
			`"parseFeed: no member of Feed reads the payload, whose kind is "`,
		}, []string{`pickUnionMember("Feed"`, "TargetTags", "noMemberReads"}},
		{"pass_through", "", naming.TypeScriptUnknownUnionMemberPassThrough, []string{
			"function noMemberReads(union: string): ValidationResult {",
			"  if (payload === undefined) {\n    return input as Feed;\n  }",
			"  if (index < 0) {\n    return input as Feed;\n  }",
			`return value === null || value === undefined ? true : noMemberReads("Feed");`,
			`return index < 0 ? noMemberReads("Feed") :`,
			`const index = withPicks(() => pickUnionMember("Feed", payload));`,
		}, []string{"FeedTags", "parseFeed expects an object input", "no member of Feed reads the payload"}},
	} {
		source := renderFeedUnions(t, unionKeysNaming(tc.tagged, tc.unknown))
		for _, want := range tc.wants {
			if !strings.Contains(source, want) {
				t.Errorf("%s: validators/unions.ts lacks %q:\n%s", tc.name, want, source)
			}
		}
		for _, unwanted := range tc.unwanted {
			if strings.Contains(source, unwanted) {
				t.Errorf("%s: validators/unions.ts holds %q", tc.name, unwanted)
			}
		}
	}
}

// TestUnionKeysBehavior type-checks the feed-unions package under each mode
// (tsc) and runs testdata/union_keys_runtime.test.ts in it under bun, with
// UNION_KEYS_MODE naming the mode.
func TestUnionKeysBehavior(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-parser check in -short mode")
	}
	var cases []tsPackageCase
	for _, mode := range unionKeysModes {
		cases = append(cases, tsPackageCase{name: mode.name, schema: loadFeedUnions(t, mode.name), naming: unionKeysNaming(mode.tagged, mode.unknown)})
	}
	typesRoot, bunPath := buildTSPackages(t, cases)
	if t.Failed() {
		return
	}
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	const name = "union_keys_runtime.test.ts"
	source, err := os.ReadFile(filepath.Join(filepath.Dir(currentFile), "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range unionKeysModes {
		t.Run(mode.name, func(t *testing.T) {
			dir := filepath.Join(typesRoot, mode.name)
			// Staged after tsc ran, which does not know bun:test.
			staged := filepath.Join(dir, name)
			if err := os.WriteFile(staged, source, 0o644); err != nil {
				t.Fatal(err)
			}
			run := exec.Command(bunPath, "test", staged)
			run.Dir = dir
			run.Env = append(os.Environ(), "UNION_KEYS_MODE="+strings.TrimPrefix(mode.name, "feed-unions-"))
			out, err := run.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", name, err, out)
			}
			if !strings.Contains(string(out), " 0 fail") {
				t.Fatalf("unexpected bun test summary for %s:\n%s", name, out)
			}
			if testing.Verbose() {
				t.Logf("%s:\n%s", name, out)
			}
		})
	}
}
