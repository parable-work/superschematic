package behaviorlayout_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// commentMembersFixture is the DB service whose Doc composes Comments
// beside a version graph (#1037): a Plan, the graph's root, with an
// audience and deletedAt, and its members Item and Stage, whose status is
// a Workflow.
const commentMembersFixture = "testdata/services/fixture-comment-members-db"

// versionGraphFixture is a DB service with a version graph and no table
// that composes a behavior.
const versionGraphFixture = "../../loader/tsreader/testdata/services/fixture-version-graph-db"

// A schema with a version graph and a table that composes Comments names
// each member of the graph under the layout's members, apart from its
// types (#1037): the member's table and its entity key, ref, tombstone and
// root columns, the root's type, table, key and live condition, and the
// graph's ref table, its key and the column a discarded ref has set, as
// the graph's descriptor names them. A member whose table composes
// behaviors is among the types too, read there by its row's key.
func TestTheLayoutNamesAGraphsMembersForComments(t *testing.T) {
	layout := layoutOfFixture(t, commentMembersFixture, "fixture-comment-members-db")
	uuid := func(field, column string) behaviorlayout.Column {
		return behaviorlayout.Column{Field: field, Column: column, Type: "Identity.UUID"}
	}
	member := func(name, table string) *behaviorlayout.Member {
		return &behaviorlayout.Member{
			Type:         name,
			Table:        table,
			Key:          uuid("entityKey", "entity_key"),
			Ref:          "ref_id",
			Tombstone:    "deleted_on_ref",
			Root:         "plan_id",
			RootType:     "Plan",
			RootTable:    "plan",
			RootKey:      uuid("id", "id"),
			RootLive:     &behaviorlayout.Live{Column: "deleted_at"},
			RefTable:     "plan_ref",
			RefKey:       "id",
			RefDiscarded: "deleted_at",
		}
	}
	want := map[string]*behaviorlayout.Member{"Item": member("Item", "item"), "Stage": member("Stage", "stage")}
	if !reflect.DeepEqual(layout.Members, want) {
		got, _ := json.MarshalIndent(layout.Members, "", "  ")
		t.Errorf("the layout's members = %s", got)
	}
	// The types are the tables that compose behaviors, as before: the
	// conversation's and the member whose status is a Workflow, by its
	// row's key. Neither the root nor the other member is among them.
	var types []string
	for name := range layout.Types {
		types = append(types, name)
	}
	slices.Sort(types)
	if !slices.Equal(types, []string{"Doc", "Stage"}) {
		t.Errorf("the layout's types = %v, want Doc and Stage", types)
	}
	if key := layout.Types["Stage"].Key; key.Column != "id" {
		t.Errorf("Stage's key in types = %+v, want its row's id", key)
	}
}

// The members are there only for a schema that has both: a conversation
// with no version graph, and a version graph beside tables that compose
// other behaviors alone, write the document they wrote before, with no
// members member (#1037).
func TestTheLayoutNamesMembersOnlyBesideComments(t *testing.T) {
	reg := registry.New(naming.Default())
	of := func(schemaDir string, edit func(*testing.T, string) string) *behaviorlayout.Layout {
		t.Helper()
		dir := filepath.FromSlash(schemaDir)
		if edit != nil {
			dir = edit(t, dir)
		}
		schema, err := loader.LoadService(dir, loader.WithRegistry(reg))
		if err != nil {
			t.Fatal(err)
		}
		layout, err := behaviorlayout.Of(schema, reg)
		if err != nil {
			t.Fatal(err)
		}
		return layout
	}
	// A conversation and no graph.
	comments := of(commentsFixture, nil)
	if comments == nil || comments.Members != nil {
		t.Errorf("fixture-comments-db's members = %+v, want none", comments)
	}
	encoded, err := json.Marshal(comments)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"members"`) {
		t.Errorf("fixture-comments-db's document holds a members member: %s", encoded)
	}
	// A graph and no behavior: no document at all.
	if graph := of(versionGraphFixture, nil); graph != nil {
		t.Errorf("fixture-version-graph-db's layout = %+v, want none", graph)
	}
	// A graph beside a Workflow alone: the fixture with Doc's conversation
	// taken away.
	if workflow := of(commentMembersFixture, withoutComments); workflow == nil || workflow.Members != nil || workflow.Types["Stage"] == nil {
		t.Errorf("the layout without Comments = %+v, want Stage and no members", workflow)
	}
}

// withoutComments copies the fixture at dir to a directory of the test's
// own with Doc's conversation taken away, and returns the copy.
func withoutComments(t *testing.T, dir string) string {
	t.Helper()
	base, err := filepath.Abs(filepath.FromSlash("../../loader/tsreader/testdata/tsconfig.base.json"))
	if err != nil {
		t.Fatal(err)
	}
	edits := map[string][2]string{
		"package.json":             {},
		"schema.config.ts":         {},
		"src/index.ts":             {},
		"src/service.generated.ts": {},
		"tsconfig.json":            {"../../../../../loader/tsreader/testdata/tsconfig.base.json", filepath.ToSlash(base)},
		"src/plans.schema.ts":      {" implements Comments<Doc, {}>", ""},
	}
	out := filepath.Join(t.TempDir(), filepath.Base(dir))
	if err := os.MkdirAll(filepath.Join(out, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, edit := range edits {
		source, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		text := string(source)
		if edit[0] != "" {
			if !strings.Contains(text, edit[0]) {
				t.Fatalf("%s does not hold %q", name, edit[0])
			}
			text = strings.Replace(text, edit[0], edit[1], 1)
		}
		if err := os.WriteFile(filepath.Join(out, filepath.FromSlash(name)), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return out
}
