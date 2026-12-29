package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// ddlSchema is a soft-deletable table with indexes of every option, and
// raw SQL at both places (D83).
func ddlSchema() *ir.Schema {
	s := ir.NewSchema("ddl", ir.SchemaKindDB)
	text := ir.TypeRef{Name: "string"}
	s.Types["Note"] = &ir.TypeDef{
		Name: "Note", Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
			{Name: "slug", TypeRef: text, Required: true},
			{Name: "body", TypeRef: text, Required: true},
			{Name: "postedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true},
			{Name: "deletedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
		},
		Indexes: []ir.IndexDef{
			{Keys: ir.IndexKeys("postedAt"), Method: ir.IndexMethodBRIN},
			{Keys: ir.IndexKeys("body"), Name: "body_trgm", Method: ir.IndexMethodGIN, Ops: "gin_trgm_ops"},
			{Keys: ir.IndexKeys("slug"), Name: "live_slug", Unique: true, Where: "slug <> ''"},
		},
		RawSQL: []ir.RawSQLDef{
			{ID: "note_words", Up: "CREATE OR REPLACE FUNCTION note_words(t text) RETURNS int AS $$ SELECT array_length(regexp_split_to_array(t, '\\s+'), 1) $$ LANGUAGE sql IMMUTABLE", After: ir.RawSQLAfterTables},
			{ID: "note_digest", Up: "CREATE OR REPLACE VIEW note_digest AS SELECT id, note_words(body) AS words FROM note", Down: "DROP VIEW IF EXISTS note_digest"},
		},
	}
	s.Scalars["Temporal.DateTime"] = &ir.ScalarDef{Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}}
	return s
}

// TestIndexOptionsAndRawSQL: an @index's method, operator class and
// predicate reach create.sql, the operator class enables its extension, a
// unique index's predicate is ANDed with the soft-delete one, and the raw
// SQL runs at its place, its down first in drop.sql (D83).
func TestIndexOptionsAndRawSQL(t *testing.T) {
	out, err := Generate(ddlSchema(), Options{SchemaName: "ddl"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	create, drop := read("create.sql"), read("drop.sql")
	for _, want := range []string{
		"CREATE EXTENSION IF NOT EXISTS pg_trgm;",
		"CREATE INDEX idx_note_posted_at ON note USING BRIN (posted_at);",
		"CREATE INDEX idx_note_body_trgm ON note USING GIN (body gin_trgm_ops);",
		"CREATE UNIQUE INDEX uq_note_live_slug ON note USING BTREE (slug) WHERE (slug <> '') AND deleted_at IS NULL;",
		"-- note_words (Note)\nCREATE OR REPLACE FUNCTION note_words",
		"-- note_digest (Note)\nCREATE OR REPLACE VIEW note_digest AS SELECT id, note_words(body) AS words FROM note;",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("create.sql lacks %q:\n%s", want, create)
		}
	}
	tables, indexes, view := strings.Index(create, "CREATE OR REPLACE FUNCTION note_words"), strings.Index(create, "-- Create indexes"), strings.Index(create, "CREATE OR REPLACE VIEW note_digest")
	if !(tables < indexes && indexes < view) {
		t.Errorf("the raw SQL that runs after the tables (%d) must precede the indexes (%d), and the rest follow them (%d)", tables, indexes, view)
	}
	if down := strings.Index(drop, "DROP VIEW IF EXISTS note_digest;"); down < 0 || down > strings.Index(drop, "DROP TABLE") {
		t.Errorf("drop.sql must undo the raw SQL before it drops the tables:\n%s", drop)
	}

	// A raw SQL piece that cannot run again fails the build, as a backstop
	// to verification.
	bad := ddlSchema()
	bad.Types["Note"].RawSQL = []ir.RawSQLDef{{ID: "plain", Up: "CREATE INDEX plain ON note (body)"}}
	if _, err := Generate(bad, Options{SchemaName: "ddl"}); err == nil || !strings.Contains(err.Error(), `@rawSql "plain" up statement 1 cannot run again`) {
		t.Errorf("Generate = %v, want the idempotence refusal", err)
	}
}

// TestColumnChecksScalarPatternAndList: scalar bounds intersect with Validate
// bounds, Postgres-safe patterns emit ~ checks while unsafe ones (Auth.JWT)
// are omitted, and 1D list columns emit cardinality and enum-array checks.
func TestColumnChecksScalarPatternAndList(t *testing.T) {
	int64Ptr := func(n int64) *int64 { return &n }
	floatPtr := func(f float64) *float64 { return &f }
	intPtr := func(n int) *int { return &n }

	s := ir.NewSchema("checks", ir.SchemaKindDB)
	s.Scalars["Finance.Money"] = &ir.ScalarDef{
		Name: "Finance.Money", LanguagePrimitive: ir.LanguageNumber,
		Minimum: int64Ptr(0), Maximum: int64Ptr(9007199254740991),
		TypeMappings: map[string]string{"sql": "BIGINT"},
	}
	s.Scalars["Identity.Slug"] = &ir.ScalarDef{
		Name: "Identity.Slug", LanguagePrimitive: ir.LanguageString,
		MinLength: 1, MaxLength: 255, Pattern: `^[a-z0-9]+(?:[-_][a-z0-9]+)*$`,
		TypeMappings: map[string]string{"sql": "CITEXT"},
	}
	s.Scalars["Auth.JWT"] = &ir.ScalarDef{
		Name: "Auth.JWT", LanguagePrimitive: ir.LanguageString,
		Pattern:      `^[A-Za-z0-9-_]+\.[A-Za-z0-9-_]+\.[A-Za-z0-9-_]+$`,
		TypeMappings: map[string]string{"sql": "TEXT"},
	}
	s.Enums["Tag"] = &ir.EnumDef{
		Name:   "Tag",
		Values: []ir.EnumValueDef{{Name: "Urgent", SerializedAs: "urgent"}, {Name: "Normal", SerializedAs: "normal"}},
	}
	s.Types["Item"] = &ir.TypeDef{
		Name: "Item", Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
			{Name: "price", TypeRef: ir.TypeRef{Name: "Finance.Money"}, Required: true, ValueRules: ir.ValueRules{ValidateMax: floatPtr(5000)}},
			{Name: "slug", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true},
			{Name: "token", TypeRef: ir.TypeRef{Name: "Auth.JWT"}},
			{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ValueRules: ir.ValueRules{ValidatePattern: `^[A-Z]{2}-[0-9]{3}$`}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "Tag", IsArray: true}, Required: true, ValueRules: ir.ValueRules{ValidateListMin: intPtr(1), ValidateListMax: intPtr(3)}},
		},
	}

	out, err := Generate(s, Options{SchemaName: "checks"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	create := string(raw)
	for _, want := range []string{
		`CONSTRAINT ck_item_price CHECK (price >= 0 AND price <= 5000)`,
		`CONSTRAINT ck_item_slug CHECK (length(slug) >= 1 AND length(slug) <= 255 AND slug ~ '^[a-z0-9]+(?:[-_][a-z0-9]+)*$')`,
		`CONSTRAINT ck_item_code CHECK (code ~ '^[A-Z]{2}-[0-9]{3}$')`,
		`CONSTRAINT ck_item_tags CHECK (cardinality(tags) >= 1 AND cardinality(tags) <= 3 AND tags <@ ARRAY['urgent', 'normal']::text[])`,
	} {
		if !strings.Contains(create, want) {
			t.Errorf("create.sql lacks %q:\n%s", want, create)
		}
	}
	if strings.Contains(create, "ck_item_token") {
		t.Errorf("Auth.JWT pattern incompatible with Postgres must not emit a CHECK:\n%s", create)
	}
}
