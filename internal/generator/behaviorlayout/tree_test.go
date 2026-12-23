package behaviorlayout_test

import (
	"slices"
	"strings"
	"testing"
)

// ptTreeFixture is the DB service whose Page is a tree with an order, a
// trash and fields a copy leaves out, and whose Folder is one with the
// fewest members of a config (#1360).
const ptTreeFixture = "../../loader/tsreader/testdata/services/fixture-pt-tree-db"

// The layout document of tables that compose Tree (#1360): the fields a copy
// leaves out are marked; a RichText field carries its schema, which names
// the attribute of a card that points at a page; updatedAt is named, since a
// delete, a restore and a purge write the rows below their row; and the
// deadline queue is there for a table with a trash alone.
// testdata/fixture-pt-tree-db.layout.json is the document the adapters of
// every language are written against.
func TestPtTreeLayout(t *testing.T) {
	layout := layoutOfFixture(t, ptTreeFixture, "fixture-pt-tree-db")
	page, folder := layout.Types["Page"], layout.Types["Folder"]
	if page == nil || folder == nil {
		t.Fatalf("the layout has no Page or no Folder: %+v", layout.Types)
	}
	var uncopied, owners, asks []string
	body := ""
	for _, field := range page.Spec.Fields {
		if field.Uncopied {
			uncopied = append(uncopied, field.Name)
		}
		if field.Owner {
			owners = append(owners, field.Name)
		}
		if field.Name == "body" {
			body = string(field.Schema)
		}
	}
	slices.Sort(uncopied)
	if want := []string{"agentAccess", "audience", "audienceNamed", "effectiveAgents", "effectiveAudience", "note", "number", "slug"}; !slices.Equal(uncopied, want) {
		t.Errorf("a copy of a page leaves out %q, want %q", uncopied, want)
	}
	if want := []string{"owner"}; !slices.Equal(owners, want) {
		t.Errorf("a copy of a page holds its caller in %q, want %q", owners, want)
	}
	for _, use := range page.Uses {
		for _, op := range use.Operations {
			if op.Asks != "" {
				asks = append(asks, use.ID+"."+op.Name+":"+op.Asks)
			}
		}
	}
	if want := []string{"Tree.copy:read"}; !slices.Equal(asks, want) {
		t.Errorf("the operations of a page that write and only read their row: %q, want %q", asks, want)
	}
	if !strings.Contains(body, `"x-rich-text"`) || !strings.Contains(body, "PageCard") {
		t.Errorf("body's schema = %s, want the document's", body)
	}
	if page.UpdatedAt != "updated_at" || page.Deadlines == nil || page.Live == nil {
		t.Errorf("Page: updatedAt %q, deadlines %+v, live %+v", page.UpdatedAt, page.Deadlines, page.Live)
	}
	for _, field := range folder.Spec.Fields {
		if field.Uncopied {
			t.Errorf("a copy of a folder leaves out %s, a required field with no default", field.Name)
		}
	}
	if folder.Deadlines != nil || folder.Live != nil {
		t.Errorf("Folder: deadlines %+v, live %+v, want neither", folder.Deadlines, folder.Live)
	}
}

// A table with no Tree has nothing marked: no behavior copies its rows
// (#1360).
func TestPtTreeUncopiedOfNoTree(t *testing.T) {
	layout := layoutOfFixture(t, orderedFixture, "fixture-ordered-db")
	for name, table := range layout.Types {
		for _, field := range table.Spec.Fields {
			if field.Uncopied || field.Owner || field.Schema != nil {
				t.Errorf("%s.%s is marked for a copy, and %s composes no Tree", name, field.Name, name)
			}
		}
	}
}
