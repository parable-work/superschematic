package writer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemafile"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestWritersRoundTripChecks: every writer writes a class's own @check
// declarations and the reader reads them back, with those the class takes
// from the one it extends. TypeScript names a member of an enum, and writes
// a decimal as text; AutoGenerate keeps its version.
func TestWritersRoundTripChecks(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-checks-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	want := normalizeIR(t, schema)
	for _, target := range []Format{FormatTS, FormatJSON, FormatYAML} {
		if got := normalizeIR(t, writeAndReload(t, schema, target)); got != want {
			t.Errorf("IR mismatch after TS -> %s round trip\nwant:\n%s\ngot:\n%s", target, want, got)
		}
	}
	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src", "grants.schema.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`@check<Period>({ name: "window", when: { endsAt: { isNull: false }, startsAt: { isNull: false } }, require: { endsAt: { gt: { field: "startsAt" } } }, message: "It has to end after it starts." })`,
		`@check<Grant>({ name: "second_person", require: { approver: { ne: { field: "requester" } } }, message: "Nobody approves their own access." })`,
		`@check<Grant>({ name: "personal", when: { scope: { eq: GrantScope.Personal } }, require: { member: { isNull: false } }, message: "Choose whose access it is." })`,
		`@check<Grant>({ name: "seat_count", require: { anyOf: [{ seats: { isNull: true } }, { seats: { between: [1, 500], notIn: [13] } }] }, message: "From 1 to 500 seats, and not 13." })`,
		`id: AutoGenerate<Identity.UUID, { version: 7 }>;`,
	} {
		if !strings.Contains(string(data), line) {
			t.Errorf("written TypeScript lacks %q:\n%s", line, data)
		}
	}
	if n := strings.Count(string(data), `name: "window"`); n != 1 {
		t.Errorf("the check of the class it extends is written %d times", n)
	}
}

// TestWritersKeepTheDigitsOfACheck: a number that no float64 holds reads the
// same from every form it is written in.
func TestWritersKeepTheDigitsOfACheck(t *testing.T) {
	number := json.Number("0.1234567890123456789")
	schema := ir.NewSchema("shares", ir.SchemaKindGeneral)
	schema.Scalars["Generic.Decimal"] = &ir.ScalarDef{Name: "Generic.Decimal", LanguagePrimitive: ir.LanguageString}
	schema.Types["Share"] = &ir.TypeDef{
		Name: "Share", Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{{Name: "part", TypeRef: ir.TypeRef{Name: "Generic.Decimal"}, Required: true}},
		Checks: []*ir.CheckDef{{Name: "known", Message: "There is no such share.", Require: &ir.CheckCondition{
			Fields: map[string]*ir.CheckTest{"part": {In: []any{number, json.Number("1")}}},
		}}},
	}
	for _, target := range []Format{FormatJSON, FormatYAML} {
		written := writeAndReload(t, schema, target)
		if got := written.Types["Share"].Checks[0].Require.Fields["part"].In[0]; got != number {
			t.Errorf("written as %s, the check compares with %v", target, got)
		}
	}
}

// TestTypeScriptRefusesAChecksClassItCannotWrite: a class that a DB schema
// writes without decorators, or with its own alone, loses no @check.
func TestTypeScriptRefusesAChecksClassItCannotWrite(t *testing.T) {
	no := false
	check := &ir.CheckDef{Name: "said", Message: "Say it.", Require: &ir.CheckCondition{Fields: map[string]*ir.CheckTest{"text": {IsNull: &no}}}}
	for name, def := range map[string]*ir.TypeDef{
		"an alias":     {Role: ir.RoleEmbeddedStruct},
		"a projection": {Role: ir.RoleProjection, Projection: &ir.ProjectionDef{Source: "Page", Name: "page_view", Migration: "20260902120000"}},
		"a query":      {Role: ir.RoleQuery, Query: &ir.QueryDef{Name: "pages", SQL: "SELECT 1"}},
	} {
		def.Name, def.Checks = "Said", []*ir.CheckDef{check}
		document := &schemafile.Document{Name: "pages-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{"Said": def}}
		if _, err := Write(document, FormatTS); err == nil || !strings.Contains(err.Error(), "carr") {
			t.Errorf("%s with a check is written: %v", name, err)
		}
	}
}
