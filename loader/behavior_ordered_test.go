package loader

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// The fixture of #1316's Ordered: a database whose Row is ordered within
// its sheet on its rank field, whose View is ordered across the table, and
// whose Task is ordered within its lane, a text it may hold none of.
const orderedDBFixture = "../internal/loader/tsreader/testdata/services/fixture-ordered-db"

// TestOrderedFixtureLoads: the fixture loads with no warning and no error;
// Row and View stay tables whose rank carries Ordered, Row's config read as
// the TypeScript form wrote it and View's with none; the loader adds each
// use's position on the field's own column, optional, with an index, and
// for each use a shared table of its ends (RowRankEnds), keyed by the scope
// alone with no relation to a row and @optimistic's version, and no queue,
// since Ordered arms no deadline, hears no write and emits no event; and
// the expanded IR is held to its golden.
func TestOrderedFixtureLoads(t *testing.T) {
	var warnings []string
	warn := WithWarnings(func(d *verify.Diagnostic) { warnings = append(warnings, d.Msg) })
	db, err := LoadService(filepath.FromSlash(orderedDBFixture), warn)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("the fixture's warnings =\n%q\nwant none", warnings)
	}
	row, view := db.Types["Row"], db.Types["View"]
	if row == nil || len(row.TypeBehaviors()) > 0 || !row.Optimistic || view == nil || !view.Optimistic {
		t.Fatalf("Row = %s, View = %s", marshal(t, row), marshal(t, view))
	}
	if refs := row.FieldBehaviors(); len(refs) != 1 || refs[0].Name != "Ordered" || refs[0].Field != "rank" ||
		!strings.Contains(string(refs[0].Config), `"within":"sheet"`) {
		t.Errorf("Row's uses = %s", marshal(t, refs))
	}
	if refs := view.FieldBehaviors(); len(refs) != 1 || refs[0].Name != "Ordered" || refs[0].Field != "rank" || strings.Contains(string(refs[0].Config), "within") {
		t.Errorf("View's uses = %s", marshal(t, refs))
	}
	task := db.Types["Task"]
	if task == nil || !task.Optimistic {
		t.Fatalf("Task = %s", marshal(t, task))
	}
	if refs := task.FieldBehaviors(); len(refs) != 1 || refs[0].Name != "Ordered" || refs[0].Field != "rank" ||
		!strings.Contains(string(refs[0].Config), `"within":"lane"`) {
		t.Errorf("Task's uses = %s", marshal(t, refs))
	}
	for _, td := range []*ir.TypeDef{row, view, task} {
		var owned []string
		for _, fd := range td.Fields {
			if fd.Owned() {
				owned = append(owned, fd.Name+":"+fd.TypeRef.Name+":"+map[bool]string{true: "required", false: "optional"}[fd.Required])
			}
		}
		if want := []string{"rank:string:optional"}; !slices.Equal(owned, want) {
			t.Errorf("%s's owned fields = %v, want %v", td.Name, owned, want)
		}
		indexed := slices.ContainsFunc(td.Indexes, func(index ir.IndexDef) bool {
			return slices.Equal(index.Keys, []string{"rank"}) && !index.Unique
		})
		if !indexed {
			t.Errorf("%s's indexes = %s, want one on rank", td.Name, marshal(t, td.Indexes))
		}
	}
	for _, name := range []string{"RowRankEnds", "ViewRankEnds", "TaskRankEnds"} {
		ends := db.Types[name]
		if ends == nil || ends.Origin != ir.OriginBehavior || ends.BehaviorTable == nil || ends.BehaviorTable.Use != "rank" || ends.BehaviorTable.RowField != "" || !ends.Optimistic {
			t.Fatalf("%s = %s", name, marshal(t, ends))
		}
		var fields []string
		for _, fd := range ends.Fields {
			fields = append(fields, fd.Name)
			if fd.Relation != nil {
				t.Errorf("%s.%s relates to %s: a shared table holds no row's key", name, fd.Name, fd.Relation.Type)
			}
		}
		if !slices.Equal(fields, []string{"scope", "first", "last", "moves"}) || !ends.Fields[0].Key {
			t.Errorf("%s's fields = %v, its first a key %v", name, fields, ends.Fields[0].Key)
		}
	}
	for _, kind := range []string{ir.BehaviorQueueDeadlines, ir.BehaviorQueueChanges, ir.BehaviorQueueEvents} {
		if queue := db.BehaviorQueueOf("Row", kind); queue != nil {
			t.Errorf("Row's %s queue = %s, want none", kind, queue.Name)
		}
	}
	compareExpanded(t, db, "fixture-ordered-db.expanded.json")
}
