package loader

import (
	"path/filepath"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestViewReadsItsTablesRowVersion (#1054): a @source view of an
// @optimistic table may list _version, the version the table keeps in a
// column no field of the class declares. fixture-optimistic-api's views of
// Shelf do, the result of each of its table operations among them and of an
// operation written by hand, and the loader takes them: the field is no
// @virtual one, and it is no field the view leaves out of its source.
func TestViewReadsItsTablesRowVersion(t *testing.T) {
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	api, err := LoadService(filepath.Join(services, "fixture-optimistic-api"))
	if err != nil {
		t.Fatalf("LoadService(fixture-optimistic-api): %v", err)
	}
	for _, name := range []string{"ShelfView", "ShelfLabel"} {
		view := api.Types[name]
		if view == nil || view.Source == nil {
			t.Fatalf("%s is no @source view: %+v", name, view)
		}
		var version *ir.FieldDef
		for _, f := range view.Fields {
			if f.Name == "_version" {
				version = f
			}
		}
		if version == nil {
			t.Fatalf("%s has no _version field", name)
		}
		if version.Virtual || version.TypeRef.Name != "Generic.Int64" || !version.Required {
			t.Errorf("%s._version = %+v, want a required Generic.Int64 that is not @virtual", name, version)
		}
		if len(view.Source.Virtual) != 0 {
			t.Errorf("%s's @virtual fields = %v, want none", name, view.Source.Virtual)
		}
	}
	want := map[string]string{
		"listShelves": ir.TableOperationList,
		"getShelf":    ir.TableOperationRead,
		"createShelf": ir.TableOperationCreate,
		"updateShelf": ir.TableOperationUpdate,
		"deleteShelf": ir.TableOperationDelete,
		"shelfLabel":  "",
	}
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			kind, known := want[op.Name]
			if !known {
				t.Errorf("unexpected operation %s", op.Name)
				continue
			}
			delete(want, op.Name)
			switch {
			case kind == "" && op.TableOperation != nil:
				t.Errorf("%s is a table operation: %+v", op.Name, op.TableOperation)
			case kind != "" && (op.TableOperation == nil || op.TableOperation.Kind != kind || op.TableOperation.Type != "Shelf"):
				t.Errorf("%s's table operation = %+v, want a %s of Shelf", op.Name, op.TableOperation, kind)
			}
		}
	}
	for name := range want {
		t.Errorf("no operation %s", name)
	}
}
