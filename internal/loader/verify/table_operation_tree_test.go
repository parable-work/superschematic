package verify_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// A row rule is asked of the row a route names, and a delete and a restore
// of a Tree table write the rows below it too, so the loader refuses one on
// either (#1360). A read, a list, an update and the trash keep theirs.
func TestARowRuleIsNoRuleOfATreesDelete(t *testing.T) {
	services := filepath.Join("..", "tsreader", "testdata", "services")
	for name, refused := range map[string]string{
		"deleteSection":       "delete",
		"restoreSection":      "restore",
		"getSection":          "",
		"updateSection":       "",
		"listSections":        "",
		"listDeletedSections": "",
	} {
		db, err := loader.LoadService(filepath.Join(services, "fixture-pt-servers-db"))
		if err != nil {
			t.Fatal(err)
		}
		api, err := loader.LoadService(filepath.Join(services, "fixture-pt-servers-api"))
		if err != nil {
			t.Fatal(err)
		}
		var op *ir.FieldDef
		for _, set := range api.OperationSets {
			for _, declared := range set.Operations {
				if declared.Name == name {
					op = declared
				}
			}
		}
		if op == nil {
			t.Fatalf("the fixture has no %s", name)
		}
		op.TableOperation = &ir.TableOperation{By: []string{"deletedBy"}, Deleted: op.TableOperation.Deleted}
		in := verify.Input{Database: db, Dependencies: map[string]ir.SchemaKind{db.Name: db.Kind}, ExternalTypes: map[string]*ir.TypeDef{}}
		for typeName, td := range db.Types {
			in.ExternalTypes[db.Name+"."+typeName] = td
		}
		err = verify.CheckTableOperations(api, in).Err()
		told := err != nil && strings.Contains(err.Error(), "by names who may "+refused+" the row of its key, and Tree's")
		if told != (refused != "") {
			t.Errorf("%s with a row rule: %v", name, err)
		}
	}
}
