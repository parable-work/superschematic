package tswriter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/loader/jsonreader"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// developmentDocuments holds development mode's General documents of the
// engine examples, copied into migrateplan's testdata (D117).
const developmentDocuments = "../../migrateplan/testdata/development"

func readDevelopment(t *testing.T, name string) *schemafile.Document {
	t.Helper()
	path := filepath.Join(developmentDocuments, name+".schema.json")
	doc, err := jsonreader.ReadFileWith(path, filepath.Base(path), nil)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// TestTablesWritesTheTableFormOfAGeneralSchema: with Tables, as format
// --to=ts writes a file, development mode's General documents are written
// as the tables they publish as (D117): a key the database makes, the
// Workflow as the field status: Workflow<{ ... }>, the other behaviors as
// ones the class implements, and descriptions as comments. Without it the
// type keeps @behavior, as a General service holds it.
func TestTablesWritesTheTableFormOfAGeneralSchema(t *testing.T) {
	for _, name := range []string{"notes", "batches", "jobs", "workers"} {
		doc := readDevelopment(t, name)
		got, err := WriteContext(doc, &Context{Tables: true})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		golden := filepath.Join("testdata", "tables", name+".schema.ts")
		if goldentest.Updating() {
			if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(golden, got, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			t.Fatalf("%v (run with -update)", err)
		}
		if string(got) != string(want) {
			t.Errorf("%s: the table form differs from %s (run with -update)\ngot:\n%s", name, golden, got)
		}
		if strings.Contains(string(got), "@behavior") {
			t.Errorf("%s: the table form writes @behavior:\n%s", name, got)
		}
	}

	doc := readDevelopment(t, "notes")
	described := doc.Description
	kept, err := WriteContext(doc, nil)
	if err == nil || !strings.Contains(err.Error(), "schema-level comments and descriptions have no TypeScript form") {
		t.Fatalf("a General document written whole keeps its description, which TypeScript has no form of: %v\n%s", err, kept)
	}
	doc.Description = ""
	note := *doc.Types["Note"]
	note.Fields = nil
	doc.Types["Note"] = &note
	kept, err = WriteContext(doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kept), `@behavior("Comments")`) || strings.Contains(string(kept), "implements") {
		t.Errorf("without Tables a General type keeps @behavior:\n%s", kept)
	}
	if doc.Description != "" || readDevelopment(t, "notes").Description != described {
		t.Errorf("the writer changed the document it was given")
	}
}

// TestTablesRefusesAFieldTheWorkflowLowersTo: a type with a field status
// cannot take its Workflow as status: Workflow<{ ... }>, so the writer
// refuses it, naming the field (D117).
func TestTablesRefusesAFieldTheWorkflowLowersTo(t *testing.T) {
	doc := &schemafile.Document{Name: "tickets", Kind: ir.SchemaKindGeneral, Types: map[string]*ir.TypeDef{
		"Ticket": {
			Name: "Ticket", Role: ir.RoleEmbeddedStruct,
			Behaviors: []ir.BehaviorRef{{Name: "Workflow"}},
			Fields:    []*ir.FieldDef{{Name: "status", TypeRef: ir.TypeRef{Name: "string"}}},
		},
	}}
	_, err := WriteContext(doc, &Context{Tables: true})
	want := "type Ticket has a field status, and its Workflow lowers to the field form status: Workflow<{ ... }>"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("WriteContext = %v, want %q", err, want)
	}
}

// TestWritesRoleReviewOptions verifies UserRole<{ review: { permission } }>
// and @userAdministration({ review: { permission } }) round-trip through tswriter (#625).
func TestWritesRoleReviewOptions(t *testing.T) {
	dbDoc := &schemafile.Document{
		Name: "auth-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Role": {
				Name:     "Role",
				Role:     ir.RoleDBTable,
				UserRole: &ir.UserRoleTrait{Review: &ir.RoleReviewConfig{Permission: "roles.review"}},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Key: true, Required: true},
					{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
				},
			},
		},
	}
	dbOut, err := WriteContext(dbDoc, nil)
	if err != nil {
		t.Fatalf("WriteContext(db): %v", err)
	}
	if !strings.Contains(string(dbOut), `UserRole<{ review: { permission: "roles.review" } }>`) {
		t.Errorf("db output missing UserRole review config:\n%s", dbOut)
	}

	apiDoc := &schemafile.Document{
		Name: "auth-api",
		Kind: ir.SchemaKindAPI,
		OperationSets: []*ir.OperationSet{
			{
				Name: "AccountAdmin",
				UserAdministration: &ir.UserAdministrationConfig{
					Review: &ir.RoleReviewConfig{Permission: "roles.review"},
				},
			},
		},
	}
	apiOut, err := WriteContext(apiDoc, nil)
	if err != nil {
		t.Fatalf("WriteContext(api): %v", err)
	}
	if !strings.Contains(string(apiOut), `review: { permission: "roles.review" }`) {
		t.Errorf("api output missing userAdministration review config:\n%s", apiOut)
	}
}

func TestWriteEnqueueOnChangeBackfillOnWhenChange(t *testing.T) {
	doc := &schemafile.Document{
		Name: "shop-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"OrderShipped": {
				Name: "OrderShipped",
				Role: ir.RoleEmbeddedStruct,
				Queue: &ir.QueueDef{
					Key:         "orderId",
					OnDuplicate: ir.QueueOnDuplicateReplace,
				},
				Fields: []*ir.FieldDef{
					{Name: "orderId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
			"Order": {
				Name: "Order",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
					{Name: "note", TypeRef: ir.TypeRef{Name: "string"}},
				},
				EnqueueOnChange: []*ir.EnqueueOnChange{
					{
						Queue:                "OrderShipped",
						On:                   []string{"insert", "update"},
						When:                 []*ir.EnqueueCondition{{Field: "note", NotNull: true}},
						Message:              map[string]string{"orderId": "id"},
						Backfill:             true,
						BackfillOnWhenChange: true,
					},
				},
			},
		},
	}
	out, err := WriteContext(doc, nil)
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	got := string(out)
	if !strings.Contains(got, `backfill: true, backfillOnWhenChange: true`) {
		t.Errorf("expected backfill and backfillOnWhenChange in output:\n%s", got)
	}
}

// TestTablesLowersExtensionBehaviorWithValueField checks that WriteContext
// lowers an extension behavior whose declaration names a value field to field
// form when ctx.Registry is supplied (matching migrateplan's lowering).
func TestTablesLowersExtensionBehaviorWithValueField(t *testing.T) {
	reg := registry.New(naming.Default())
	if err := reg.RegisterBehavior(registry.BehaviorSpec{
		Declaration: json.RawMessage(`{
			"name": "Rating",
			"value": "score",
			"configSchema": {"type": "object", "properties": {"max": {"type": "integer"}}},
			"fields": [{"name": "score", "type": "Generic.Int64"}]
		}`),
	}); err != nil {
		t.Fatalf("RegisterBehavior: %v", err)
	}
	doc := &schemafile.Document{
		Name: "reviews",
		Kind: ir.SchemaKindGeneral,
		Types: map[string]*ir.TypeDef{
			"Review": {
				Name: "Review",
				Role: ir.RoleEmbeddedStruct,
				Behaviors: []ir.BehaviorRef{
					{Name: "Rating", Config: json.RawMessage(`{"max":5}`)},
				},
				Fields: []*ir.FieldDef{
					{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
		},
	}

	got, err := WriteContext(doc, &Context{Registry: reg, Tables: true})
	if err != nil {
		t.Fatalf("WriteContext with registry: %v", err)
	}
	text := string(got)
	if !strings.Contains(text, "score: Rating<{ max: 5 }>;") {
		t.Errorf("expected extension behavior lowered to field form score: Rating<{ max: 5 }>;\ngot:\n%s", text)
	}
	if strings.Contains(text, "implements Rating") {
		t.Errorf("expected field form rather than implements:\n%s", text)
	}

	// Open config members and integer literals survive both a hand-built
	// document and the same document after a check by the registry.
	ref := &doc.Types["Review"].Behaviors[0]
	ref.Config = json.RawMessage(`{"max":5,"extra":{"items":[1.25,9007199254740993]}}`)
	behavior, _ := reg.Behavior(ref.Name)
	uncached, err := WriteContext(doc, &Context{Registry: reg, Tables: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := behavior.ValidateUse(ref); err != nil {
		t.Fatal(err)
	}
	cached, err := WriteContext(doc, &Context{Registry: reg, Tables: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(cached) != string(uncached) || !strings.Contains(string(cached), "extra: { items: [1.25, 9007199254740993] }") {
		t.Fatalf("unprepared:\n%s\nprepared:\n%s", uncached, cached)
	}

	// Without ctx.Registry, CoreValues knows no value field for Rating and
	// falls back to implements form.
	withoutReg, err := WriteContext(doc, &Context{Tables: true})
	if err != nil {
		t.Fatalf("WriteContext without registry: %v", err)
	}
	if !strings.Contains(string(withoutReg), "implements Rating<") {
		t.Errorf("expected implements fallback without registry:\n%s", withoutReg)
	}

	// Conflicting own field named after the extension behavior's value field is refused.
	conflict := &schemafile.Document{
		Name: "reviews",
		Kind: ir.SchemaKindGeneral,
		Types: map[string]*ir.TypeDef{
			"Review": {
				Name:      "Review",
				Role:      ir.RoleEmbeddedStruct,
				Behaviors: []ir.BehaviorRef{{Name: "Rating"}},
				Fields:    []*ir.FieldDef{{Name: "score", TypeRef: ir.TypeRef{Name: "string"}}},
			},
		},
	}
	if _, err := WriteContext(conflict, &Context{Registry: reg, Tables: true}); err == nil || !strings.Contains(err.Error(), "has a field score") {
		t.Fatalf("expected conflict error for own score field, got: %v", err)
	}
}

// TestWritesIdentityTableNamingOptions: the User trait's apiKey and OAuth
// options and the UserRole trait's proposal are written back into the
// trait's config (#661).
func TestWritesIdentityTableNamingOptions(t *testing.T) {
	id := &ir.FieldDef{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Key: true, Required: true}
	doc := &schemafile.Document{
		Name: "auth-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Account": {
				Name: "Account",
				Role: ir.RoleDBTable,
				User: &ir.UserTrait{
					Login:      "email",
					APIKey:     &ir.IdentityTableNaming{Table: "auth_api_keys", Columns: map[string]string{"user": "account_id"}},
					OAuthToken: &ir.IdentityTableNaming{Table: "auth_oauth_tokens"},
				},
				Fields: []*ir.FieldDef{id, {Name: "email", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true}},
			},
			"Role": {
				Name: "Role",
				Role: ir.RoleDBTable,
				UserRole: &ir.UserRoleTrait{
					Review:   &ir.RoleReviewConfig{Permission: "roles.review"},
					Proposal: &ir.IdentityTableNaming{Table: "auth_role_proposals"},
				},
				Fields: []*ir.FieldDef{
					id,
					{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
				},
			},
		},
	}
	out, err := WriteContext(doc, nil)
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	for _, want := range []string{
		`User<{ login: "email"; apiKey: { table: "auth_api_keys"; columns: { user: "account_id" } }; oauthToken: { table: "auth_oauth_tokens" } }>`,
		`UserRole<{ review: { permission: "roles.review" }; proposal: { table: "auth_role_proposals" } }>`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output missing %s:\n%s", want, out)
		}
	}
}
