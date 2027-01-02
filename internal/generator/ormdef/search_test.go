package ormdef

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

func physicalTable(name string, fields ...string) sqlutil.TableModel {
	table := sqlutil.TableModel{Type: name, Name: name, Quoted: sqlutil.QuoteIdentifier(name), Key: "Row_Id"}
	for _, field := range fields {
		column := "Col_" + field
		table.Columns = append(table.Columns, sqlutil.ColumnModel{
			Field: field, Name: column, Quoted: sqlutil.QuoteIdentifier(column), Def: &ir.FieldDef{Name: field},
		})
	}
	table.Columns = append(table.Columns, sqlutil.ColumnModel{Field: "id", Name: "Row_Id", Quoted: `"Row_Id"`})
	return table
}

func TestCalendarUsesStableSubtableAndPhysicalNames(t *testing.T) {
	td := &ir.TypeDef{Name: "Meeting", CalendarSources: []ir.CalendarSourceDef{
		{Field: "start", End: "end", Title: "title", Kind: "meeting", Permission: "read"},
		{Occurrences: true, Title: "title", Kind: "meeting"},
	}}
	schema := &ir.Schema{Types: map[string]*ir.TypeDef{td.Name: td}}
	var tables []sqlutil.TableModel
	for _, sub := range []string{"Last", "First"} {
		schema.Types[sub] = &ir.TypeDef{Name: sub, BehaviorTable: &ir.BehaviorTable{Row: td.Name, Use: "Recurrence", Table: "occurrences", RowField: "parent"}}
		tables = append(tables, physicalTable(sub, "parent", "key", "due", "dueAt", "state"))
	}
	for _, gen := range []Generator{Go, TypeScript, Rust} {
		m := NewModel(schema, tables, gen)
		sources, err := m.CalendarSources(td)
		if err != nil {
			t.Fatal(err)
		}
		if len(sources) != 2 || sources[0].Name != "meeting.start" || sources[0].Permission != "read" || sources[1].Name != "meeting.occurrences" {
			t.Fatalf("%s calendar %+v", gen, sources)
		}
		occ := sources[1].Occurrences
		wantTable, wantRow := "Last", "Col_parent"
		if gen == Go {
			wantTable, wantRow = `"Last"`, `"Col_parent"`
		}
		if occ == nil || occ.Table != wantTable || occ.Row != wantRow || occ.DueAt == "" || occ.State == "" {
			t.Fatalf("%s occurrences %+v", gen, occ)
		}
		delete(m.Tables, "Last")
		if _, err := m.CalendarSources(td); err == nil || !strings.HasPrefix(err.Error(), string(gen)+":") {
			t.Fatalf("%s unreported missing table %v", gen, err)
		}
	}
}

func TestSearchWireMembersAndDialectProjection(t *testing.T) {
	td := &ir.TypeDef{Name: "Doc", Searchable: &ir.SearchableDef{Title: "label", Body: []string{"text"}, Scope: "project", Queue: "indexDoc"},
		Audience: &ir.AudienceDef{Public: true}, Attachments: &ir.AttachmentsDef{}}
	index := &ir.TypeDef{Name: ir.SearchIndexTypeName, SearchIndex: true, SearchFolds: true}
	env := &ir.TypeDef{Name: ir.EnvironmentSearchIndexTypeName, SearchIndex: true, SearchFolds: true}
	files := &ir.TypeDef{Name: ir.AttachmentsTypeName(td.Name), RowTable: &ir.RowTable{RowField: "doc"}}
	messages := &ir.TypeDef{Name: "Comments", BehaviorTable: &ir.BehaviorTable{Row: td.Name, RowField: "doc", Behavior: "Comments", Table: "messages"}}
	schema := &ir.Schema{Types: map[string]*ir.TypeDef{td.Name: td, index.Name: index, env.Name: env, files.Name: files, messages.Name: messages}}
	tables := []sqlutil.TableModel{
		physicalTable(td.Name, "label", "text", "project", ir.EffectiveAudienceField, ir.EffectiveAgentsField),
		physicalTable(index.Name), physicalTable(env.Name),
		physicalTable(files.Name, "doc", ir.AttExtractedField, ir.AttStateField),
		physicalTable(messages.Name, "doc", "body", "state", "message"),
	}
	for i := range 3 {
		tables[i].TenantScoped = true
		tables[i].TenantColumn = "tenant"
	}
	tables[0].TenantColumn = "owner_tenant"
	for _, gen := range []Generator{Go, TypeScript, Rust} {
		m := NewModel(schema, tables, gen)
		search, err := m.Searchable(td)
		if err != nil {
			t.Fatal(err)
		}
		if search.Table != `"Doc"` || search.Title != `"Col_label"` || search.KeyType != "uuid" || !search.UUID ||
			search.Config != ir.SearchFoldedConfig || search.Queue != "indexDoc" || search.Scope != `"Col_project"` ||
			search.Audience == nil || !search.Audience.Public || search.Files == nil || search.Files.Row != `"Col_doc"` ||
			search.Comments == nil || search.Comments.Order != `"Col_message"` || !search.TenantScoped {
			t.Fatalf("%s search %+v", gen, search)
		}
		environment, err := m.EnvironmentSearch()
		if err != nil || environment == nil || !environment.TenantScoped || environment.Config != search.Config {
			t.Fatalf("%s environment %+v, %v", gen, environment, err)
		}
		if gen == TypeScript {
			if search.TenantColumn != "owner_tenant" || environment.TenantColumn != "tenant" {
				t.Fatalf("wrong tenant column for %s", gen)
			}
		} else if search.TenantColumn != "" || environment.TenantColumn != "" {
			t.Fatalf("unexpected tenant column for %s", gen)
		}
		onSQLite := search.SQLite([]string{"sqlite_text"}, gen)
		if onSQLite.KeyType != "text" || onSQLite.Document != "" || onSQLite.Config != "" || onSQLite.FTS == "" || (onSQLite.IndexAudience == nil) != (gen == Rust) {
			t.Fatalf("%s SQLite %+v", gen, onSQLite)
		}
		if search.Body[0] != `"Col_text"` || search.Document == "" || search.FTS != "" {
			t.Fatalf("%s Postgres changed %+v", gen, search)
		}
		wire, err := json.Marshal(onSQLite)
		if err != nil || strings.Contains(string(wire), `"tenantColumn"`) != (gen == TypeScript) || strings.Contains(string(wire), `"indexAudience"`) != (gen != Rust) {
			t.Fatalf("%s wire %s / %v", gen, wire, err)
		}
		if out, err := JSON(m.Searchable(nil)); out != "" || err != nil {
			t.Fatalf("unexpected absent definition %q, %v", out, err)
		}
	}
}

func TestSharedKeyUsesResolvedColumnClass(t *testing.T) {
	table := physicalTable("Items")
	key := table.KeyColumn()
	key.Def = &ir.FieldDef{Name: "id", TypeRef: ir.TypeRef{Name: "Custom.UUID"}}
	key.Type = "TEXT"
	m := NewModel(&ir.Schema{}, []sqlutil.TableModel{table}, Go)
	if _, sql, uuid := Key(&table); uuid || sql != "text" || m.UUIDKey(table.Type) {
		t.Fatal("a text key acquired UUID behavior from its name")
	}
	key.Def.TypeRef.Name = "Custom.Subject"
	key.Type = "UUID"
	key.Class.UUIDLike = true
	if _, sql, uuid := Key(&table); !uuid || sql != "uuid" || !m.UUIDKey(table.Type) {
		t.Fatal("a mapped UUID key lost its base62 wire encoding")
	}
}

func TestMissingHolderTableIsAnError(t *testing.T) {
	td := &ir.TypeDef{Name: "Doc", Attachments: &ir.AttachmentsDef{}}
	m := NewModel(&ir.Schema{Types: map[string]*ir.TypeDef{td.Name: td}}, nil, Go)
	_, _, err := m.RowFeatures(func(string) (string, bool) { return "", true })
	if err == nil || !strings.Contains(err.Error(), "Doc") {
		t.Fatalf("expected missing holder diagnostic, got %v", err)
	}
}
