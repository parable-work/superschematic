package loader

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/batchops"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const ptRoutesAPI, ptRoutesDB = "fixture-pt-routes-api", "fixture-pt-routes-db"

// ptRoutesLoad loads fixture-pt-routes-api, whose operations restore and
// list the deleted rows of fixture-pt-routes-db (#1360).
func ptRoutesLoad(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	api, err := LoadService(filepath.Join(services, ptRoutesAPI))
	if err != nil {
		t.Fatalf("LoadService(%s): %v", ptRoutesAPI, err)
	}
	db, err = LoadService(filepath.Join(services, ptRoutesDB))
	if err != nil {
		t.Fatalf("LoadService(%s): %v", ptRoutesDB, err)
	}
	return api, db
}

// TestPtRoutesRestoresAreFilledFromTheirDeclarations: a POST whose path
// holds the key and ends in /restore is a restore, with or without a body,
// and deleted stays on the list that says it (#1360). Each documents itself
// (D111), and a restore's tool is not marked destructive.
func TestPtRoutesRestoresAreFilledFromTheirDeclarations(t *testing.T) {
	api, _ := ptRoutesLoad(t)
	parent := []ir.TableOperationParent{{Param: "parentId", Relation: "parent"}}
	for name, want := range map[string]*ir.TableOperation{
		"listFolders":         {Kind: "list", Database: ptRoutesDB, Type: "Folder"},
		"listDeletedFolders":  {Kind: "list", Database: ptRoutesDB, Type: "Folder", Deleted: true, Export: true},
		"listDeletedChildren": {Kind: "list", Database: ptRoutesDB, Type: "Folder", Deleted: true, Parents: parent},
		"restoreFolder":       {Kind: "restore", Database: ptRoutesDB, Type: "Folder", Key: "id", Batch: &ir.BatchConfig{Max: 4}},
		"placeFolder":         {Kind: "restore", Database: ptRoutesDB, Type: "Folder", Key: "id", Input: "input"},
		"restoreChild":        {Kind: "restore", Database: ptRoutesDB, Type: "Folder", Key: "id", Parents: parent},
		"listDeletedMemos":    {Kind: "list", Database: ptRoutesDB, Type: "Memo", Deleted: true, By: []string{"owner"}, OverridePermission: "memos.admin"},
		"restoreMemo":         {Kind: "restore", Database: ptRoutesDB, Type: "Memo", Key: "id", By: []string{"owner"}, OverridePermission: "memos.admin"},
		"restoreSlip":         {Kind: "restore", Database: ptRoutesDB, Type: "Slip", Key: "id"},
	} {
		op := trackerOperation(t, api, name)
		if !reflect.DeepEqual(op.TableOperation, want) {
			t.Errorf("%s: tableOperation %+v, want %+v", name, op.TableOperation, want)
		}
		if op.TableOperation.Writes() != (want.Kind == "restore") || op.TableOperation.TakesPatch() != (want.Input != "") {
			t.Errorf("%s: writes %t and takes a patch %t", name, op.TableOperation.Writes(), op.TableOperation.TakesPatch())
		}
		if op.MCP == nil || op.MCP.Hidden || op.Docs == nil {
			t.Fatalf("%s: docs %+v and mcp %+v, want both given", name, op.Docs, op.MCP)
		}
		hints := op.MCP.Annotations
		if hints == nil {
			hints = ir.ResolveMCPToolAnnotations(op.Docs.ReplayMode, op.MCP.Additive)
		}
		if hints.DestructiveHint || hints.ReadOnlyHint != (want.Kind == "list") {
			t.Errorf("%s: annotations %+v", name, hints)
		}
	}
	batch := trackerOperation(t, api, "batchRestoreFolder")
	if batch.RestPath != "folders/batch-restore-folder" || batch.BatchOperation == nil || batch.BatchOperation.Input || batch.BatchOperation.Max != 4 {
		t.Errorf("batchRestoreFolder = %s %+v", batch.RestPath, batch.BatchOperation)
	}
	if export := trackerOperation(t, api, "exportDeletedFolders"); export.RestPath != "trash/folders/export-deleted-folders" {
		t.Errorf("exportDeletedFolders = %s", export.RestPath)
	}
}

// TestPtRoutesRestoresAreHeldToTheirTable holds a restore and a list of
// deleted rows to a table that keeps them (#1360), one case per message.
func TestPtRoutesRestoresAreHeldToTheirTable(t *testing.T) {
	loaded, db := ptRoutesLoad(t)
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	body := func(schema *ir.Schema, field *ir.FieldDef) {
		view := schema.Types["PlaceFolderInput"]
		if view == nil {
			view = schema.Inputs["PlaceFolderInput"]
		}
		view.Fields = append(view.Fields, field)
	}
	label := func(op *ir.FieldDef) { op.TypeRef.Name = "LabelView" }
	for _, test := range []struct {
		name string
		edit func(schema *ir.Schema, op func(string) *ir.FieldDef)
		want []string
	}{
		{"a restore of a table without deletedAt", func(_ *ir.Schema, op func(string) *ir.FieldDef) { label(op("restoreSlip")) },
			[]string{"Slips.restoreSlip: a restore brings back a row a delete kept, and Label has no deletedAt: a delete removes its rows, and none is left to restore"}},
		{"a deleted list of a table without deletedAt", func(_ *ir.Schema, op func(string) *ir.FieldDef) { label(op("listDeletedSlips")) },
			[]string{"Slips.listDeletedSlips: deleted lists the rows a delete kept, and Label has no deletedAt: a delete removes its rows; leave deleted out"}},
		{"deleted on a read", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getFolder").TableOperation.Deleted = true },
			[]string{"Folders.getFolder: deleted lists the soft-deleted rows of a table, and this is a read; leave deleted out"}},
		{"deleted on a restore", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("restoreMemo").TableOperation.Deleted = true
		},
			[]string{"Memos.restoreMemo: deleted lists the soft-deleted rows of a table, and this is a restore; leave deleted out"}},
		{"a restore that answers a list", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("restoreMemo").TypeRef.IsArray = true },
			[]string{"Memos.restoreMemo: a POST creates a row of Memo and answers its view, not a list"}},
		{"a restore whose result is nullable", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("restoreMemo").Required = false },
			[]string{"Memos.restoreMemo: its result is Nullable; a restore answers the row's view, and 404 when the key holds no deleted row"}},
		{"a path that does not end in /restore", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("restoreMemo").RestPath = "memos/{id}/undelete" },
			[]string{"Memos.restoreMemo: a POST creates a row of Memo, and its path holds {id}, a row's key; an update of that row is a PATCH, and a restore of it a POST whose path ends in /restore"}},
		{"a restore with two bodies", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("placeFolder").Arguments = append(op("placeFolder").Arguments, &ir.ArgumentDef{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
		}, []string{"Folders.placeFolder: a restore takes one body argument, a @source view of Folder, beside its path's parameters, and this takes input, note"}},
		{"a restore with a view of another table", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("placeFolder").Arguments[1].TypeRef.Name = "CreateMemoInput"
		}, []string{"Folders.placeFolder: its body CreateMemoInput is @source(Memo) and its result FolderView is @source(Folder); a @tableOperation reads and writes one table"}},
		{"a restore with a required member", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			body(schema, &ir.FieldDef{Name: "position", TypeRef: ir.TypeRef{Name: "number"}, Required: true})
		}, []string{
			"Folders.updateFolder: its body PlaceFolderInput requires position; an update's members are all optional, each one left out leaving its column as it is: write position: Nullable<…>",
			"Folders.placeFolder: its body PlaceFolderInput requires position; a restore's members are all optional, each one left out leaving its column as it is: write position: Nullable<…>",
		}},
		{"a restore that sets deletedAt", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			body(schema, &ir.FieldDef{Name: "deletedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}})
		}, []string{
			"Folders.updateFolder: its body PlaceFolderInput sets deletedAt, an audit field, which the repository stamps; leave the field out of the view",
			"Folders.placeFolder: its body PlaceFolderInput sets deletedAt, an audit field, which the repository stamps; leave the field out of the view",
		}},
		{"a restore that sets the key", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			body(schema, &ir.FieldDef{Name: "id", TypeRef: uuid})
		}, []string{
			"Folders.updateFolder: its body PlaceFolderInput sets id, the key, which Folder generates; leave the field out of the view",
			"Folders.placeFolder: its body PlaceFolderInput sets id, the key, which Folder generates; leave the field out of the view",
		}},
		{"a sort on a restore", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("restoreMemo").Arguments = append(op("restoreMemo").Arguments, &ir.ArgumentDef{Name: "sort", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Sort: []string{"text"}})
		}, []string{"Memos.restoreMemo: argument sort is a SortBy, which orders a list; a restore has none"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := copyOf(t, loaded)
			test.edit(api, func(name string) *ir.FieldDef { return trackerOperation(t, api, name) })
			var got []string
			for _, d := range verify.CheckTableOperations(api, verify.Input{Database: db}).Errors {
				got = append(got, d.Error())
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("got  %s\nwant %s", strings.Join(got, "\n     "), strings.Join(test.want, "\n     "))
			}
		})
	}
	// A batch repeats a restore, and no other POST (#819).
	api := copyOf(t, loaded)
	trackerOperation(t, api, "createMemo").TableOperation.Batch = &ir.BatchConfig{}
	if got := batchops.Problems(api, db); len(got) != 1 || !strings.HasPrefix(got[0], "Memos.createMemo: batch repeats an update (PATCH), a delete (DELETE) or a restore") {
		t.Errorf("a batch of a create: %q", got)
	}
}

// TestPtRoutesDeletedIsTrueOrLeftOut reads the option of the decorator.
func TestPtRoutesDeletedIsTrueOrLeftOut(t *testing.T) {
	dec, ok := registry.New(naming.Naming{}).Decorator("tableOperation", registry.TargetOperation)
	if !ok {
		t.Fatal("tableOperation decorator not registered")
	}
	op := &ir.FieldDef{Name: "list"}
	if err := dec.Apply(registry.Node{Field: op}, []any{map[string]any{"deleted": true}}, registry.Site{}); err != nil || !op.TableOperation.Deleted {
		t.Errorf("deleted: true gives %+v, %v", op.TableOperation, err)
	}
	if err := dec.Apply(registry.Node{Field: &ir.FieldDef{Name: "list"}}, []any{map[string]any{"deleted": false}}, registry.Site{}); err == nil || !strings.Contains(err.Error(), "deleted is true, or left out") {
		t.Errorf("deleted: false: %v", err)
	}
}
