package sdkgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestPtServersTreeWritesNameTheirTable: a move, a copy, a delete and a
// restore of a tree's row name its table, as a create and an update do, so
// the live client marks the lists that watch it stale; what reads the tree
// writes nothing (#1360).
func TestPtServersTreeWritesNameTheirTable(t *testing.T) {
	services := filepath.Join("..", "..", "loader", "tsreader", "testdata", "services")
	schema, err := loader.LoadService(filepath.Join(services, "fixture-pt-servers-api"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	type live struct {
		table string
		read  bool
	}
	got := map[string]live{}
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			// Both tables have a tree, so its operations are Section's here.
			got[op.Name] = live{writeTable(op), readsByPost(op)}
		}
	}
	for name, want := range map[string]live{
		"createPage": {"Page", false}, "updatePage": {"Page", false}, "deletePage": {"Page", false}, "restorePage": {"Page", false},
		"listPages": {"", false}, "listDeletedPages": {"", false},
		"treeMoveTo": {"Section", false}, "treeCopy": {"Section", false}, "rankMoveToEnd": {"Section", false}, "treeSubtree": {"", true}, "treeAncestors": {"", true},
	} {
		if have, ok := got[name]; !ok || have != want {
			t.Errorf("%s is %+v (declared %t), want %+v", name, have, ok, want)
		}
	}
}
