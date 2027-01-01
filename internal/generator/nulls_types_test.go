package generator

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestNullsAreApartInTheGeneratedTypes: a member of an update's or a
// restore's body whose null clears its column has a third state in the Go,
// Rust and Python types (#1260). A column that is never null, a create's
// body and a class an operation also answers have two. TypeScript's types
// say null in each, since undefined is the third.
func TestNullsAreApartInTheGeneratedTypes(t *testing.T) {
	root := testpaths.TempDir(t)
	every := map[string]any{}
	for _, language := range []string{"go", "typescript", "python", "rust"} {
		every[language] = map[string]any{"enabled": true}
	}
	runServed(t, root, nullsDB, nullsAPI, func(_, api *schemaconfig.SchemaConfig) {
		api.Outputs = map[string]any{"types": every}
	})
	source := func(path ...string) string {
		t.Helper()
		text, err := os.ReadFile(filepath.Join(append([]string{root, "types"}, path...)...))
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(`[ \t]+`).ReplaceAllString(string(text), " ")
	}
	for language, test := range map[string]struct {
		source string
		// wants are the members, by the class that holds them.
		wants map[string][]string
	}{
		"go": {source("go", nullsAPI, "types.go"), map[string][]string{
			"type UpdateCardInput struct": {
				"Title string `", "Priority *GenericInt64 `", "ParentId InputField[IdentityUUID] `", "Note InputField[string] `",
				"Passcode InputField[string] `", "Body InputField[RichText] `", "Stage InputField[*CardStage] `",
				"Tags InputField[[]string] `", "Data InputField[GenericJSON] `",
			},
			"type RestoreCardInput struct": {"Title string `", "ParentId InputField[IdentityUUID] `"},
			"type StickerInput struct":     {"Label InputField[string] `"},
			"type CreateCardInput struct":  {"Note string `"},
			"type CardPlace struct":        {"ParentId *IdentityUUID `", "Note string `"},
		}},
		"rust": {source("rust", nullsAPI, "src", "types.rs"), map[string][]string{
			"pub struct UpdateCardInput": {
				"title: Option<String>,", "priority: Option<GenericInt64>,", "parent_id: Option<Option<IdentityUUID>>,",
				"note: Option<Option<String>>,", "passcode: Option<Option<String>>,", "body: Option<Option<RichText>>,",
				"stage: Option<Option<CardStage>>,", "tags: Option<Option<Vec<String>>>,", "data: Option<GenericJSON>,",
			},
			"pub struct RestoreCardInput": {"title: Option<String>,", "parent_id: Option<Option<IdentityUUID>>,"},
			"pub struct StickerInput":     {"label: Option<Option<String>>,"},
			"pub struct CreateCardInput":  {"note: Option<String>,"},
			"pub struct CardPlace":        {"parent_id: Option<IdentityUUID>,", "note: Option<String>,"},
		}},
		"typescript": {source("typescript", nullsAPI, "types", "types.ts"), map[string][]string{
			"interface UpdateCardInput": {"title?: string | null;", "note?: string | null;", "tags?: string[] | null;"},
			"interface CardPlace":       {"note?: string | null;"},
		}},
	} {
		for class, members := range test.wants {
			_, body, found := strings.Cut(test.source, class+" {")
			body, _, _ = strings.Cut(body, "\n}")
			if !found {
				t.Errorf("%s has no %s", language, class)
			}
			for _, member := range members {
				if !strings.Contains(body, member) {
					t.Errorf("%s: %s lacks %q:%s", language, class, member, body)
				}
			}
		}
	}

	python := source("python", nullsAPI, "schemas_types_fixture_nulls_api", "types.py")
	kept := regexp.MustCompile(`for name, wire_name in \((.*?)\):\n`)
	for class, want := range map[string]string{
		"UpdateCardInput":  "parentId note passcode body stage estimate points pinned dueOn remindAt tags data",
		"RestoreCardInput": "parentId note",
		"StickerInput":     "label color",
		"CreateCardInput":  "",
		"CardPlace":        "",
	} {
		_, body, found := strings.Cut(python, "class "+class+"(BaseModel):")
		body, _, _ = strings.Cut(body, "\nclass ")
		if !found {
			t.Errorf("python has no %s", class)
		}
		var names []string
		if match := kept.FindStringSubmatch(body); match != nil {
			for _, name := range regexp.MustCompile(`, "(\w+)"\)`).FindAllStringSubmatch(match[1], -1) {
				names = append(names, name[1])
			}
		}
		if got := strings.Join(names, " "); got != want {
			t.Errorf("python: %s writes the null of %q, want %q", class, got, want)
		}
	}
}
