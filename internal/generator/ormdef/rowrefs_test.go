package ormdef_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/ormdef"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// Start with real Comments, audience, references and attachments columns.
// Scope each table and the release queue so omissions are observable.
func rowFeatureTables(t *testing.T) (*ir.Schema, []sqlutil.TableModel) {
	t.Helper()
	schema, err := loader.LoadService("../../loader/tsreader/testdata/services/fixture-references-db")
	if err != nil {
		t.Fatal(err)
	}
	tables, err := sqlutil.TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	schema.Tenancy = &ir.TenancyConfig{}
	schema.Types["AttachmentReleased"].TenantScoped = true
	for i := range tables {
		tables[i].TenantScoped = true
		tables[i].TenantColumn = ir.TenantIDColumn
	}
	return schema, tables
}

func TestRowFeaturesDefinitions(t *testing.T) {
	schema, tables := rowFeatureTables(t)
	note := schema.Types["Note"]
	note.Audience.Owner = "ownerId" // resolve the column on the to-one field
	note.Audience.Public = true
	note.Searchable = &ir.SearchableDef{Queue: "IndexNote"}
	note.Attachments.Sanitize = &ir.AttachmentsSanitizeDef{StripExif: true}
	note.Attachments.Derivatives = &ir.AttachmentsDerivativesDef{
		Queue: "ReferenceCleared", Blurhash: true,
		Thumbnails: []ir.AttachmentThumbnailDef{{Name: "small", MaxWidth: 64, MaxHeight: 48, Format: "png"}},
	}

	for _, generator := range []ormdef.Generator{ormdef.Go, ormdef.TypeScript, ormdef.Rust} {
		t.Run(string(generator), func(t *testing.T) {
			m := ormdef.NewModel(schema, tables, generator)
			ts, rust := generator == ormdef.TypeScript, generator == ormdef.Rust
			refs, atts, err := m.RowFeatures(func(name string) (string, bool) {
				if ts {
					return strings.ToLower(name), true
				}
				return "", true
			})
			if err != nil {
				t.Fatal(err)
			}
			scope := ormdef.RowScope{TenantScoped: true}
			var member string
			if ts {
				scope.TenantColumn = ir.TenantIDColumn
				member = "note"
			}
			holder := refs.Holders["Note"]
			if holder.RowScope != scope || (holder.Member != nil) != ts || (ts && *holder.Member != member) {
				t.Fatalf("holder = %+v", holder)
			}
			target := refs.Targets["Note"]
			source := refs.Comments["Ticket"]
			targetScope := scope
			if rust {
				targetScope = ormdef.RowScope{}
			}
			if len(refs.Targets) != 2 || target.Member != member || target.RowScope != targetScope ||
				!target.UUID || target.Owner != `"owner"` || !target.Members || !target.Public || target.Restricted != "effective_audience" {
				t.Fatalf("targets = %+v", refs.Targets)
			}
			if source.RowScope != targetScope || source.Blocks != "blocks" || source.ID != "message" || source.State != "state" {
				t.Fatalf("comments = %+v", source)
			}
			files := atts.Holders["Note"]
			if files.RowScope != scope || files.ReleasedTenantScoped != !ts || (files.SearchQueue == "IndexNote") != !rust ||
				!files.MediaColumns || !files.VerifyMagicBytes || files.Sanitize == nil || !files.Sanitize.StripExif ||
				!files.Sanitize.RejectSvgScripts || files.Sanitize.MaxImagePixels != ir.DefaultMaxImagePixels {
				t.Fatalf("files = %+v", files)
			}
			d := files.Derivatives
			if d == nil || !d.Blurhash || d.Queue != "reference_cleared_queue" || d.QueueName != "ReferenceCleared" ||
				len(d.Thumbnails) != 1 || d.Thumbnails[0] != note.Attachments.Derivatives.Thumbnails[0] {
				t.Fatalf("derivatives = %+v", d)
			}
			// Adjusting a projection for one dialect must not change the next.
			holder.Tables[0] = "Changed"
			files.MediaTypes[0] = "changed"
			d.Thumbnails[0].Name = "changed"
			if note.RowReferences.Tables[0] != "Ticket" || note.Attachments.MediaTypes[0] != "text/*" ||
				note.Attachments.Derivatives.Thumbnails[0].Name != "small" {
				t.Fatal("row definitions mutated the schema")
			}
		})
	}
}

func TestRowFeaturesCommentsOnly(t *testing.T) {
	schema, tables := rowFeatureTables(t)
	for _, name := range []string{"Note", "Ticket"} {
		schema.Types[name].RowReferences = nil
		schema.Types[name].Attachments = nil
	}
	none := func(string) (string, bool) { return "", false }
	m := ormdef.NewModel(schema, tables, ormdef.TypeScript)
	refs, atts, err := m.RowFeaturesJSON(none)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"holders":{},"targets":{},"comments":{"Ticket":{"member":"","table":"ticket_comments_messages","row":"ticket_id","uuid":true,"tenantScoped":true,"tenantColumn":"tenant_id","blocks":"blocks","state":"state","id":"message"}}}`
	if refs != want || atts != "" {
		t.Fatalf("comments only: %s %s", refs, atts)
	}
	m = ormdef.NewModel(schema, tables, ormdef.Go)
	_, _, err = m.RowFeaturesJSON(none)
	if err == nil || !strings.HasPrefix(err.Error(), "ormgen: Ticket, whose rows hold ") || !strings.HasSuffix(err.Error(), ", has no repository") {
		t.Fatalf("missing holder repository: %v", err)
	}
	empty := ormdef.NewModel(ir.NewSchema("empty-db", ir.SchemaKindDB), nil, ormdef.Go)
	if refs, atts, err = empty.RowFeaturesJSON(none); err != nil || refs != "" || atts != "" {
		t.Fatalf("empty database: %s %s %v", refs, atts, err)
	}
}

func TestRowFeaturesDiagnostics(t *testing.T) {
	schema, tables := rowFeatureTables(t)
	files := schema.Types["Note"].Attachments
	files.Derivatives = &ir.AttachmentsDerivativesDef{Queue: "Ticket"}
	for _, generator := range []ormdef.Generator{ormdef.Go, ormdef.TypeScript, ormdef.Rust} {
		m := ormdef.NewModel(schema, tables, generator)
		all := func(string) (string, bool) { return "", true }
		for _, tc := range []struct{ release, message string }{
			{"Missing", "Missing is no queue"},
			{"AttachmentReleased", "derivatives.queue Ticket is no queue"},
		} {
			files.Released = tc.release
			_, _, err := m.RowFeatures(all)
			want := string(generator) + ": @attachments on Note: " + tc.message
			if err == nil || err.Error() != want {
				t.Fatalf("want %s, got %v", want, err)
			}
		}
	}
}

func TestReferenceTargetRequiresOneKeyOnAPlainTable(t *testing.T) {
	key := &ir.FieldDef{Key: true}
	if !ormdef.ReferenceTarget(&ir.TypeDef{Role: ir.RoleDBTable, Borrowed: "other-db", Fields: []*ir.FieldDef{nil, key}}) {
		t.Fatal("a borrowed table can be an explicit target")
	}
	for _, td := range []*ir.TypeDef{
		nil,
		{Role: ir.RoleDBTable},
		{Role: ir.RoleDBTable, Fields: []*ir.FieldDef{key, key}},
		{Role: ir.RoleDBTable, Fields: []*ir.FieldDef{key}, Projection: &ir.ProjectionDef{}},
		{Role: ir.RoleDBTable, Fields: []*ir.FieldDef{key}, GraphMember: &ir.GraphMemberConfig{}},
		{Role: ir.RoleDBTable, Fields: []*ir.FieldDef{key}, SearchIndex: true},
	} {
		if ormdef.ReferenceTarget(td) {
			t.Errorf("unexpected target %+v", td)
		}
	}
}
