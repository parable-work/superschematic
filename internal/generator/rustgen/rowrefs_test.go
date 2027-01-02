package rustgen

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/ormdef"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

func TestRowFeaturesRustHoldersAndBorrowedTargets(t *testing.T) {
	schema := multiTenantDBSchema(t, true)
	tables, err := sqlutil.TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A scoped parent is sufficient even without a scoped sub-table.
	for i := range tables {
		if tables[i].Type == ir.RowReferencesTypeName("Project") {
			tables[i].TenantScoped = false
		}
	}
	schema.Types["Task"].Borrowed = "tasks-db"
	repositories := map[string]bool{"Project": true, "Task": true, "Workspace": true}
	refs, atts, err := rowFeaturesOf(ormdef.NewModel(schema, tables, ormdef.Rust), repositories)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs.Holders["Project"].Tables, []string{"Task"}) {
		t.Fatalf("explicit borrowed target: %+v", refs.Holders)
	}
	// The field order is part of the generated Rust source.
	check := func(holder any, want string) {
		t.Helper()
		got, err := json.Marshal(holder)
		if err != nil || string(got) != want {
			t.Errorf("holder = %s (%v), want %s", got, err, want)
		}
	}
	check(refs.Holders["Project"], `{"table":"project_references","row":"project_id","uuid":true,"tables":["Task"],"maxPerRow":1000,"tenantScoped":true}`)
	check(atts.Holders["Project"], `{"table":"project_attachments","row":"project_id","uuid":true,"maxFileBytes":104857600,"maxRowBytes":1073741824,"maxFiles":100,"released":"attachment_released_queue","releasedTenantScoped":true,"tenantScoped":true}`)

	schema.Types["Project"].RowReferences.Tables = nil
	refs, _, err = rowFeaturesOf(ormdef.NewModel(schema, tables, ormdef.Rust), repositories)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs.Targets) != 3 || !slices.Equal(refs.Holders["Project"].Tables, []string{"Project", "Workspace"}) {
		t.Fatalf("implicit targets: %+v", refs)
	}
	delete(repositories, "Task")
	refs, _, err = rowFeaturesOf(ormdef.NewModel(schema, tables, ormdef.Rust), repositories)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs.Targets) != 2 || len(refs.Holders["Project"].Tables) != 0 {
		t.Fatalf("no borrowed repository: %+v", refs)
	}
}
