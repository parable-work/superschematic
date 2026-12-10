package verify

import (
	"encoding/json"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func collaborativeSchema(fields []*ir.FieldDef, collabCfg any, extra ...func(*ir.Schema, *ir.TypeDef)) *ir.Schema {
	raw, err := json.Marshal(collabCfg)
	if err != nil {
		panic(err)
	}
	td := &ir.TypeDef{
		Name:  "Note",
		Owner: "src/note.schema.ts",
		Role:  ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{
			{Name: "Collaborative", Implements: true, Config: raw},
		},
		Fields: fields,
	}
	schema := &ir.Schema{
		Name: "notes-db",
		Kind: ir.SchemaKindDB,
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID": {Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString},
			"Generic.Int64": {Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber},
			"Generic.JSON":  {Name: "Generic.JSON", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": ir.JSONSchemaAnyType}},
		},
		Types: map[string]*ir.TypeDef{
			"Note": td,
			"Author": {
				Name: "Author",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
				},
			},
			"NoteMeta": {
				Name:      "NoteMeta",
				Role:      ir.RoleEmbeddedStruct,
				JsonField: true,
				Fields: []*ir.FieldDef{
					{Name: "summary", TypeRef: ir.TypeRef{Name: "string"}},
				},
			},
		},
		Enums: map[string]*ir.EnumDef{
			"NoteStatus": {
				Name:   "NoteStatus",
				Values: []ir.EnumValueDef{{Name: "draft"}, {Name: "published"}},
			},
		},
	}
	for _, fn := range extra {
		fn(schema, td)
	}
	return schema
}

func TestCollaborativeConfigVerification(t *testing.T) {
	baseFields := func() []*ir.FieldDef {
		return []*ir.FieldDef{
			{Name: "id", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "meta", TypeRef: ir.TypeRef{Name: "NoteMeta"}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}},
			{Name: "attrs", TypeRef: ir.TypeRef{Name: "string", IsMap: true}},
			{Name: "payload", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
			{Name: "score", Required: true, TypeRef: ir.TypeRef{Name: "Generic.Int64"}},
			{Name: "status", Required: true, TypeRef: ir.TypeRef{Name: "NoteStatus"}},
			{Name: "author", TypeRef: ir.TypeRef{Name: "Author"}},
			{Name: "rev", Required: true, TypeRef: ir.TypeRef{Name: "Generic.Int64"}},
			{Name: "secretBody", Secret: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "encBody", Encrypted: true, TypeRef: ir.TypeRef{Name: "string"}},
		}
	}

	// Text.Markdown's pattern, and the others of the built-in scalars, are
	// ones the core runs (#1168).
	t.Run("accepts a Text.Markdown field, whose pattern has \\s and \\S", func(t *testing.T) {
		schema := collaborativeSchema(baseFields(), map[string]any{"fields": []string{"title"}}, func(schema *ir.Schema, td *ir.TypeDef) {
			schema.Scalars["Text.Markdown"] = &ir.ScalarDef{Name: "Text.Markdown", LanguagePrimitive: ir.LanguageString, Pattern: `^[\s\S]*$`}
			td.Fields[1].TypeRef.Name = "Text.Markdown"
		})
		r := &Result{}
		checkCollaborativeConfig(schema, schema.Types["Note"], schema.Types["Note"].Behaviors[0], r)
		if len(r.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", r.Errors)
		}
	})

	t.Run("accepts text, jsonField, map, Generic.JSON, and list", func(t *testing.T) {
		schema := collaborativeSchema(baseFields(), map[string]any{
			"fields":     []string{"title", "meta", "tags", "attrs", "payload"},
			"autoCommit": true,
			"history":    map[string]any{"enabled": true, "maxEntries": 50},
		})
		r := &Result{}
		checkCollaborativeConfig(schema, schema.Types["Note"], schema.Types["Note"].Behaviors[0], r)
		if len(r.Errors) != 0 {
			t.Fatalf("unexpected errors: %v", r.Errors)
		}
	})

	cases := []struct {
		name   string
		fields []string
		extra  func(*ir.Schema, *ir.TypeDef)
		want   string
	}{
		{
			name:   "refuses primary key",
			fields: []string{"id"},
			want:   "primary key",
		},
		{
			name:   "refuses relation",
			fields: []string{"author"},
			want:   "relation",
		},
		{
			name:   "refuses relation foreign key column",
			fields: []string{"authorId"},
			want:   "foreign key of relation author",
		},
		{
			name:   "refuses stateMachine field",
			fields: []string{"status"},
			extra: func(_ *ir.Schema, td *ir.TypeDef) {
				td.StateMachines = []*ir.StateMachine{{Field: "status"}}
			},
			want: "@stateMachine",
		},
		{
			name:   "refuses fenced counter",
			fields: []string{"rev"},
			extra: func(_ *ir.Schema, td *ir.TypeDef) {
				td.Fences = []*ir.Fence{{Field: "rev"}}
			},
			want: "@fenced counter",
		},
		{
			name:   "refuses non-collaborative scalar",
			fields: []string{"score"},
			want:   "not an eligible collaborative field",
		},
		{
			name:   "refuses enum field",
			fields: []string{"status"},
			want:   "not an eligible collaborative field",
		},
		{
			name:   "refuses secret field",
			fields: []string{"secretBody"},
			want:   "secret",
		},
		{
			name:   "refuses encrypted field",
			fields: []string{"encBody"},
			want:   "encrypted",
		},
		{
			name:   "refuses Constants field",
			fields: []string{"title"},
			extra: func(_ *ir.Schema, td *ir.TypeDef) {
				td.Behaviors = append(td.Behaviors, ir.BehaviorRef{
					Name:       "Constants",
					Implements: true,
					Config:     json.RawMessage(`{"fields":["title"]}`),
				})
			},
			want: "kept by Constants",
		},
		{
			name:   "refuses a pattern the core cannot run",
			fields: []string{"title"},
			extra: func(_ *ir.Schema, td *ir.TypeDef) {
				td.Fields[1].ValueRules.ValidatePattern = `^\p{L}+$`
			},
			want: `fields: title (type string) has the pattern "^\\p{L}+$", which the behaviors' core cannot run`,
		},
		{
			name:   "refuses a scalar's pattern the core cannot run",
			fields: []string{"title"},
			extra: func(schema *ir.Schema, td *ir.TypeDef) {
				schema.Scalars["Acme.Word"] = &ir.ScalarDef{Name: "Acme.Word", LanguagePrimitive: ir.LanguageString, Pattern: `^[\q]+$`}
				td.Fields[1].TypeRef.Name = "Acme.Word"
			},
			want: `the pattern "^[\\q]+$"`,
		},
		{
			name:   "refuses a @jsonField's pattern the core cannot run",
			fields: []string{"meta"},
			extra: func(schema *ir.Schema, _ *ir.TypeDef) {
				schema.Types["NoteMeta"].Fields[0].ValueRules.ValidatePattern = `^\bword$`
			},
			want: `the pattern "^\\bword$"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var extras []func(*ir.Schema, *ir.TypeDef)
			if tc.extra != nil {
				extras = append(extras, tc.extra)
			}
			schema := collaborativeSchema(baseFields(), map[string]any{"fields": tc.fields}, extras...)
			r := &Result{}
			checkCollaborativeConfig(schema, schema.Types["Note"], schema.Types["Note"].Behaviors[0], r)
			if len(r.Errors) == 0 {
				t.Fatalf("expected error containing %q, got none", tc.want)
			}
			if !strings.Contains(r.Errors[0].Msg, tc.want) {
				t.Fatalf("got error %q, want substring %q", r.Errors[0].Msg, tc.want)
			}
		})
	}
}
