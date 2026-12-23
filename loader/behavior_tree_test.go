package loader

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// The fixture of #1360's Tree: a database whose Page is a tree in a person's
// order with a trash, and whose Folder is one with the fewest members.
const ptTreeDBFixture = "../internal/loader/tsreader/testdata/services/fixture-pt-tree-db"

// TestPtTreeFixtureLoads: the fixture loads with no warning; each table
// keeps deletedWith, optional; an index on the parent, which the walks read
// a row's children by and no foreign key has; and a deadline queue for Page
// alone, whose trash purges.
func TestPtTreeFixtureLoads(t *testing.T) {
	var warnings []string
	warn := WithWarnings(func(d *verify.Diagnostic) { warnings = append(warnings, d.Msg) })
	db, err := LoadService(filepath.FromSlash(ptTreeDBFixture), warn)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("the fixture's warnings =\n%q\nwant none", warnings)
	}
	for _, name := range []string{"Page", "Folder"} {
		td := db.Types[name]
		if td == nil {
			t.Fatalf("no %s", name)
		}
		if refs := td.TableBehaviors(); !slices.ContainsFunc(refs, func(ref ir.BehaviorRef) bool { return ref.Name == "Tree" && !ref.FieldAnchored() }) {
			t.Errorf("%s's uses = %s, want Tree on the table", name, marshal(t, refs))
		}
		mark := slices.IndexFunc(td.Fields, func(fd *ir.FieldDef) bool { return fd.Name == "treeDeletedWith" })
		if mark < 0 || !td.Fields[mark].Owned() || td.Fields[mark].Required {
			t.Errorf("%s has no optional treeDeletedWith: %s", name, marshal(t, td.Fields))
		}
		var parents int
		for _, index := range td.Indexes {
			if slices.Equal(index.Keys, []string{"parent"}) && index.Origin == ir.OriginBehavior {
				parents++
			}
		}
		if parents != 1 {
			t.Errorf("%s's indexes = %s, want one on parent", name, marshal(t, td.Indexes))
		}
	}
	if db.BehaviorQueueOf("Page", ir.BehaviorQueueDeadlines) == nil {
		t.Error("Page has a trash and no deadline queue")
	}
	if queue := db.BehaviorQueueOf("Folder", ir.BehaviorQueueDeadlines); queue != nil {
		t.Errorf("Folder's deadline queue = %s, want none: it has no trash", queue.Name)
	}
	compareExpanded(t, db, "fixture-pt-tree-db.expanded.json")
}
