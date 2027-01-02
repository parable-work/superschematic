package sqlutil

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func strPtr(s string) *string     { return &s }
func floatPtr(f float64) *float64 { return &f }
func intPtr(n int) *int           { return &n }

// TestColumnDefault: a required field's Default<T, V> is its column's
// DEFAULT when V has a literal form in the column's type; every other field
// keeps its default in the decoders (D83).
func TestColumnDefault(t *testing.T) {
	field := func(def string, required bool, mods ...func(*ir.FieldDef)) *ir.FieldDef {
		f := &ir.FieldDef{Name: "f", TypeRef: ir.TypeRef{Name: "x"}, Required: required, Default: strPtr(def)}
		for _, m := range mods {
			m(f)
		}
		return f
	}
	list := func(f *ir.FieldDef) { f.TypeRef.IsArray = true }
	key := func(f *ir.FieldDef) { f.Key = true }
	rel := func(onDelete string) func(*ir.FieldDef) {
		return func(f *ir.FieldDef) { f.Relation = &ir.RelationDef{Type: "Parent", OnDelete: onDelete} }
	}
	for _, tc := range []struct {
		name   string
		field  *ir.FieldDef
		column string
		want   string
	}{
		{"text", field("placed", true), "TEXT", "'placed'"},
		{"quoted text", field("it's", true), "VARCHAR(80)", "'it''s'"},
		{"empty text", field("", true), "CITEXT", "''"},
		{"boolean", field("false", true), "BOOLEAN", "false"},
		{"integer", field("-5", true), "BIGINT", "-5"},
		{"float", field("0.5", true), "DOUBLE PRECISION", "0.5"},
		{"float as integer", field("5", true), "DOUBLE PRECISION", "5"},
		{"numeric", field("12.50", true), "NUMERIC(10,2)", "12.50"},
		{"exponent", field("1e3", true), "REAL", "1e3"},
		{"not a number", field("ten", true), "REAL", ""},
		{"optional", field("placed", false), "TEXT", ""},
		{"key", field("placed", true, key), "TEXT", ""},
		{"list", field("[]", true, list), "TEXT[]", ""},
		{"uuid", field("00000000-0000-4000-8000-000000000001", true), "UUID", ""},
		{"relation uuid", field("00000000-0000-4000-8000-00000000000A", true, rel("SET DEFAULT")), "UUID", "'00000000-0000-4000-8000-00000000000a'"},
		{"relation invalid uuid", field("not-a-uuid", true, rel("SET DEFAULT")), "UUID", ""},
		{"nullable relation set default", field("00000000-0000-4000-8000-000000000001", false, rel("SET DEFAULT")), "UUID", "'00000000-0000-4000-8000-000000000001'"},
		{"nullable relation cascade", field("00000000-0000-4000-8000-000000000001", false, rel("CASCADE")), "UUID", ""},
		{"timestamp", field("2026-01-02T03:04:05Z", true), "TIMESTAMPTZ", ""},
		{"jsonb", field("{}", true), "JSONB", ""},
		{"not a boolean", field("yes", true), "BOOLEAN", ""},
		{"not an integer", field("1.5", true), "BIGINT", ""},
	} {
		got, ok := ColumnDefault(tc.field, tc.column, nil, "")
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: ColumnDefault = %q, %v; want %q", tc.name, got, ok, tc.want)
		}
	}
	if _, ok := ColumnDefault(&ir.FieldDef{Name: "f", Required: true}, "TEXT", nil, ""); ok {
		t.Error("a field with no default has none")
	}

	// A scalar that holds any JSON value (#1055): V is JSON text, and the
	// DEFAULT the value it parses to.
	encrypted := func(f *ir.FieldDef) { f.EncryptedAtRest = true }
	for _, tc := range []struct {
		name   string
		field  *ir.FieldDef
		column string
		want   string
	}{
		{"empty list", field("[]", true), "JSONB", "'[]'::jsonb"},
		{"object, compact", field(`{ "a": [1, "it's"] }`, true), "JSONB", `'{"a":[1,"it''s"]}'::jsonb`},
		{"a JSON string", field(`"draft"`, true), "JSONB", `'"draft"'::jsonb`},
		{"json column", field("{}", true), "JSON", "'{}'::json"},
		{"text that is not JSON", field("draft", true), "JSONB", ""},
		{"null", field("null", true), "JSONB", ""},
		{"optional", field("[]", false), "JSONB", ""},
		{"key", field("[]", true, key), "JSONB", ""},
		{"list of JSON values", field("[]", true, list), "JSONB[]", ""},
		{"encrypted", field("[]", true, encrypted), "TEXT", ""},
		{"a column that holds no JSON", field("[]", true), "TEXT", ""},
	} {
		got, ok := ColumnDefault(tc.field, tc.column, &ir.ScalarDef{TypeMappings: map[string]string{"json_schema": ir.JSONSchemaAnyType}}, "")
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("any JSON, %s: ColumnDefault = %q, %v; want %q", tc.name, got, ok, tc.want)
		}
	}
}

func int64Ptr(n int64) *int64 { return &n }

// TestColumnCheck: an enum column holds its members, a number column its
// Validate and scalar bounds (keeping the tighter bound), a text column its
// length bounds and Postgres-safe pattern, and a 1D list its length bounds
// and enum-element membership; nested lists, maps, JSONB and Encrypted<T>
// get none. SQLiteExpression omits Postgres-only patterns and enum-list
// membership and uses json_array_length() for list length bounds.
func TestColumnCheck(t *testing.T) {
	enum := &ir.EnumDef{Name: "Status", Values: []ir.EnumValueDef{{Name: "Placed", SerializedAs: "placed"}, {Name: "Shipped"}, {Name: "It", SerializedAs: "it's"}}}
	money := &ir.ScalarDef{Name: "Finance.Money", Minimum: int64Ptr(0), Maximum: int64Ptr(9007199254740991)}
	slug := &ir.ScalarDef{Name: "Identity.Slug", MinLength: 1, MaxLength: 255, Pattern: `^[a-z0-9]+(?:[-_][a-z0-9]+)*$`}
	jwt := &ir.ScalarDef{Name: "Auth.JWT", Pattern: `^[A-Za-z0-9-_]+\.[A-Za-z0-9-_]+\.[A-Za-z0-9-_]+$`}
	for _, tc := range []struct {
		name       string
		field      *ir.FieldDef
		column     string
		enum       *ir.EnumDef
		scalar     *ir.ScalarDef
		wantPG     string
		wantSQLite string
	}{
		{"enum", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Status"}}, "TEXT", enum, nil,
			`status IN ('placed', 'Shipped', 'it''s')`, `status IN ('placed', 'Shipped', 'it''s')`},
		{"part of an enum, in the enum's own order", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Status"}, ValueRules: ir.ValueRules{ValidateIn: []string{"it's", "placed"}}}, "TEXT", enum, nil,
			`status IN ('placed', 'it''s')`, `status IN ('placed', 'it''s')`},
		{"bounds", &ir.FieldDef{ValidateMin: floatPtr(0), ValidateMax: floatPtr(1.5)}, "DOUBLE PRECISION", nil, nil,
			"status >= 0 AND status <= 1.5", "status >= 0 AND status <= 1.5"},
		{"minimum", &ir.FieldDef{ValidateMin: floatPtr(-10)}, "BIGINT", nil, nil,
			"status >= -10", "status >= -10"},
		{"scalar bounds", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Finance.Money"}}, "BIGINT", nil, money,
			"status >= 0 AND status <= 9007199254740991", "status >= 0 AND status <= 9007199254740991"},
		{"scalar bounds intersected with validate", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Finance.Money"}, ValidateMin: floatPtr(-5), ValidateMax: floatPtr(1000)}, "BIGINT", nil, money,
			"status >= 0 AND status <= 1000", "status >= 0 AND status <= 1000"},
		{"validate tighter than scalar", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Finance.Money"}, ValidateMin: floatPtr(10), ValidateMax: floatPtr(1e16)}, "BIGINT", nil, money,
			"status >= 10 AND status <= 9007199254740991", "status >= 10 AND status <= 9007199254740991"},
		{"lengths", &ir.FieldDef{ValidateMinLength: intPtr(1), ValidateMaxLength: intPtr(60)}, "VARCHAR(80)", nil, nil,
			"length(status) >= 1 AND length(status) <= 60", "length(status) >= 1 AND length(status) <= 60"},
		{"scalar lengths and pattern intersected", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Identity.Slug"}, ValidateMinLength: intPtr(3), ValidateMaxLength: intPtr(500)}, "TEXT", nil, slug,
			`length(status) >= 3 AND length(status) <= 255 AND status ~ '^[a-z0-9]+(?:[-_][a-z0-9]+)*$'`,
			"length(status) >= 3 AND length(status) <= 255"},
		{"pattern only", &ir.FieldDef{ValidatePattern: "^[a-z]+$"}, "TEXT", nil, nil,
			`status ~ '^[a-z]+$'`, ""},
		{"pattern with single quote", &ir.FieldDef{ValidatePattern: "^a'b$"}, "TEXT", nil, nil,
			`status ~ '^a''b$'`, ""},
		{"pattern unsafe for postgres omitted", &ir.FieldDef{ValidatePattern: "^(?=a)[a-z]+$"}, "TEXT", nil, nil,
			"", ""},
		{"scalar jwt pattern unsafe for postgres omitted", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Auth.JWT"}}, "TEXT", nil, jwt,
			"", ""},
		{"unsafe validate pattern falls back to safe scalar pattern", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Identity.Slug"}, ValidatePattern: "^(?=a).*$"}, "TEXT", nil, slug,
			`length(status) >= 1 AND length(status) <= 255 AND status ~ '^[a-z0-9]+(?:[-_][a-z0-9]+)*$'`,
			"length(status) >= 1 AND length(status) <= 255"},
		{"lengths on a number", &ir.FieldDef{ValidateMaxLength: intPtr(3)}, "BIGINT", nil, nil, "", ""},
		{"list of an enum", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Status", IsArray: true}}, "TEXT[]", enum, nil,
			`status <@ ARRAY['placed', 'Shipped', 'it''s']::text[]`, ""},
		{"list of an enum with list bounds", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Status", IsArray: true}, ValidateListMin: intPtr(1), ValidateListMax: intPtr(5)}, "TEXT[]", enum, nil,
			`cardinality(status) >= 1 AND cardinality(status) <= 5 AND status <@ ARRAY['placed', 'Shipped', 'it''s']::text[]`,
			"json_array_length(status) >= 1 AND json_array_length(status) <= 5"},
		{"list of ints with list bounds", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "int", IsArray: true}, ValidateListMin: intPtr(2)}, "BIGINT[]", nil, nil,
			"cardinality(status) >= 2", "json_array_length(status) >= 2"},
		{"nested 2d list skipped", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "string", IsArray: true, IsArrayOfArrays: true}, ValidateListMin: intPtr(1)}, "JSONB", nil, nil, "", ""},
		{"jsonb list skipped", &ir.FieldDef{TypeRef: ir.TypeRef{Name: "Status", IsArray: true}, JsonField: true, ValidateListMin: intPtr(1)}, "JSONB", enum, nil, "", ""},
		{"encrypted text skipped", &ir.FieldDef{EncryptedAtRest: true, ValidateMinLength: intPtr(1), ValidatePattern: "^a$"}, "TEXT", nil, nil, "", ""},
		{"json", &ir.FieldDef{JsonField: true, ValidateMax: floatPtr(1)}, "JSONB", nil, nil, "", ""},
	} {
		check, ok := ColumnCheck(tc.field, "status", tc.column, tc.enum, tc.scalar, "")
		gotPG, gotSQLite := "", ""
		if ok {
			gotPG = check.Expression(QuoteIdentifier)
			gotSQLite = check.SQLiteExpression(QuoteIdentifier)
		}
		if gotPG != tc.wantPG {
			t.Errorf("%s: PG check %q, want %q", tc.name, gotPG, tc.wantPG)
		}
		if gotSQLite != tc.wantSQLite {
			t.Errorf("%s: SQLite check %q, want %q", tc.name, gotSQLite, tc.wantSQLite)
		}
	}
	quoted, _ := ColumnCheck(&ir.FieldDef{ValidateMax: floatPtr(5)}, "order", "BIGINT", nil, nil, "")
	if got := quoted.Expression(QuoteIdentifier); got != `"order" <= 5` {
		t.Errorf("a keyword column is quoted: %s", got)
	}
}

func TestPostgresPatternOK(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    bool
	}{
		{`^[a-z0-9]+(?:[-_][a-z0-9]+)*$`, true},
		{`^\+[1-9]\d{1,14}$`, true},
		{`^[A-Z]{2,3}$`, true},
		{`^!?/[^\x00\r\n]+$`, true},
		{`^[\s\S]*$`, true},
		{`^[A-Za-z0-9_+-]+$`, true},
		{`^[-a-z]+$`, true},
		{`^[a-z\-_]+$`, true},
		{`^a{1,255}$`, true},
		// Rejected constructs:
		{``, false},
		{`^[A-Za-z0-9-_]+\.[A-Za-z0-9-_]+$`, false}, // invalid character range in Postgres
		{`^[\w-_]+$`, false},                        // hyphen after shorthand class
		{`^(?=a)[a-z]+$`, false},                    // lookahead
		{`^(?!a)[a-z]+$`, false},                    // negative lookahead
		{`^(?<=a)b$`, false},                        // lookbehind
		{`^([a-z])\1$`, false},                      // backreference
		{`^\bword\b$`, false},                       // \b is backspace in Postgres ARE
		{`^\Bword$`, false},                         // \B differs in Postgres ARE
		{`^\p{L}+$`, false},                         // Unicode property escape
		{`^(?i)abc$`, false},                        // inline flag
		{`^(?P<name>a)$`, false},                    // named capture
		{`^(?<name>a)$`, false},                     // JS named capture
		{`^a++$`, false},                            // possessive quantifier
		{`^\x20a$`, false},                          // Postgres \x consumes following hex digit
		{`^a{1,256}$`, false},                       // exceeds Postgres DUPMAX (255)
		{`^a{300}$`, false},                         // exceeds Postgres DUPMAX (255)
		{`^[unclosed`, false},                       // malformed
	} {
		if got := PostgresPatternOK(tc.pattern); got != tc.want {
			t.Errorf("PostgresPatternOK(%q) = %v, want %v", tc.pattern, got, tc.want)
		}
	}
}

func TestCheckName(t *testing.T) {
	if got := CheckName("line_item", "kind"); got != "ck_line_item_kind" {
		t.Errorf("CheckName = %s", got)
	}
}

func TestValidOpclass(t *testing.T) {
	for s, want := range map[string]bool{
		"gin_trgm_ops": true, "public.vector_cosine_ops": true, "text_pattern_ops": true,
		"": false, "Gin": false, "a b": false, "ops; DROP": false,
	} {
		if ValidOpclass(s) != want {
			t.Errorf("ValidOpclass(%q) = %v", s, !want)
		}
	}
}

// TestUnquote: a quoted literal or identifier unquotes to what it holds,
// each doubled quote inside made one, which strings.Trim did not do, and
// QuoteLiteral's output round-trips.
func TestUnquote(t *testing.T) {
	for in, want := range map[string]string{
		`'it''s'`:  `it's`,
		`''`:       ``,
		`''''`:     `'`,
		`'plain'`:  `plain`,
		`"a""b"`:   `a"b`,
		`"order"`:  `order`,
		`""`:       ``,
		`name`:     `name`,
		`"`:        `"`,
		`'`:        `'`,
		`"mixed'`:  `"mixed'`,
		``:         ``,
		`'a"b'`:    `a"b`,
		`"it's"`:   `it's`,
		`x'y'`:     `x'y'`,
		`'unended`: `'unended`,
	} {
		if got := Unquote(in); got != want {
			t.Errorf("Unquote(%s) = %s, want %s", in, got, want)
		}
	}
	for _, s := range []string{"", "it's", "''", "a'b'c", `"`} {
		if got := Unquote(QuoteLiteral(s)); got != s {
			t.Errorf("Unquote(QuoteLiteral(%q)) = %q", s, got)
		}
	}
}
