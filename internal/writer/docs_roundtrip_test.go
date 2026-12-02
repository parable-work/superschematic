package writer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTSWriterRoundTripsOperationDocs: the TypeScript writer emits @docs on
// each operation that has a record and the field presentation decorators,
// under aliases because both authoring packages export docs, and reading
// its output back gives the same IR. The corpus covers the data-form legs.
func TestTSWriterRoundTripsOperationDocs(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-docs")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "orders.schema.ts"))
	if err != nil {
		t.Fatalf("reading TS output: %v", err)
	}
	for _, want := range []string{
		`import { HttpMethod, docs as apiDocs, rest } from "@superschematic/api";`,
		`import { docs as schemaDocs, icon as schemaIcon, purpose } from "@superschematic/schema";`,
		`@schemaDocs({ title: "Total" })`,
		`@purpose("The order total in **cents**, tax included.")`,
		`@schemaIcon("receipt")`,
		`@apiDocs({ title: "Get an order", description: "Returns one order by its identifier.", capability: "orders.get", lifecycle: "active", visibility: "public", audience: "shoppers", useWhen: "Use when you have an order identifier.", doNotUseWhen: "Do not use to list orders; call listOrders.", success: "Returns the order with its total.", errors: [{ code: "order_not_found", description: "No order has that identifier.", commonCorrection: "Take the identifier from a listOrders result." }] })`,
		`@apiDocs({ title: "Open a return", description: "Opens a return for one delivered order.", capability: "orders.returns.open", lifecycle: "deprecated", visibility: "preview", mappingStatus: "uncertain", replacement: "orders.returns.create", sunset: "2027-01-31" })`,
	} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("TS output missing %q:\n%s", want, got)
		}
	}

	if got, want := normalizeIR(t, writeAndReload(t, schema, FormatTS)), normalizeIR(t, schema); got != want {
		t.Fatalf("IR changed after a TS -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestTSWriterRoundTripsOperationMCP: the TypeScript writer emits @mcp,
// operation @icon (as apiIcon) and the @docs replay keys, and reading its
// output back gives the same IR. The fixture's map field has no TypeScript
// authoring form, so it is dropped first.
func TestTSWriterRoundTripsOperationMCP(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-mcp")
	if err != nil {
		t.Fatal(err)
	}
	request := schema.Types["ReturnRequest"]
	fields := request.Fields[:0]
	for _, f := range request.Fields {
		if !f.TypeRef.IsMap {
			fields = append(fields, f)
		}
	}
	request.Fields = fields

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "orders.schema.ts"))
	if err != nil {
		t.Fatalf("reading TS output: %v", err)
	}
	for _, want := range []string{
		`import { HttpMethod, QueryParam, docs as apiDocs, icon as apiIcon, mcp, rest } from "@superschematic/api";`,
		`@apiIcon("receipt")`,
		`@mcp({ handle: "get_order", invocationPolicy: "auto", _meta: { ui: { resourceUri: "ui://orders/detail" } } })`,
		`@mcp({ handle: "update_order", invocationPolicy: "ask" })`,
		`replayMode: "idempotent", idempotencyKeyPointers: ["/requestId"] })`,
		`replayMode: "compare_and_swap", expectedRevisionPointers: ["/revision"] })`,
		`@mcp({ hidden: true, reason: "Staff console only." })`,
	} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("TS output missing %q:\n%s", want, got)
		}
	}

	if got, want := normalizeIR(t, writeAndReload(t, schema, FormatTS)), normalizeIR(t, schema); got != want {
		t.Fatalf("IR changed after a TS -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestTSWriterRefusesBannerAndRuleComments (D100): tsreader strips leading
// rules and banners, rule-framed head titles, and trailing rules under the
// default attached comment rules. The TypeScript writer refuses any comment
// that would lose lines on reread rather than silently dropping them, while
// accepting mid-comment Markdown rules and text that merely contains dashes
// or emphasis, which round-trip cleanly.
func TestTSWriterRefusesBannerAndRuleComments(t *testing.T) {
	refused := []struct {
		name    string
		comment string
	}{
		{"a banner", "---- Plaid ----"},
		{"a banner run to the margin", "---- Plaid -----------------------------------------------------------"},
		{"a banner of equals", "=== Accounts ==="},
		{"a banner of hashes", "#### Accounts ####"},
		{"a banner with spaces around it", "  ---- Plaid ----  "},
		{"a rule", "-----"},
		{"a rule of equals", "====="},
		{"a rule of slashes", "//////////////"},
		{"a block rule text", "/* ***** */"},
		{"a spaced rule", "= = = = ="},
		{"a title between rules", "=====\nAccounts\n====="},
		{"a title between rules then doc", "=====\nAccounts\n=====\nEvery account a user holds."},
		{"a banner then doc", "---- Plaid ----\nThe state of a linked Plaid item."},
		{"a banner, blank line, then doc", "---- the dashboard's filter ------\n\nEach is a nullable parameter:\nnull means no filter."},
		{"a trailing rule", "The state of a linked Plaid item.\n-----------"},
		{"a trailing rule after blank line", "The state of a linked Plaid item.\n\n-----------"},
	}

	makeDoc := func(position, comment string) *schemafile.Document {
		doc := &schemafile.Document{
			Name: "fixture",
			Kind: ir.SchemaKindGeneral,
			Types: map[string]*ir.TypeDef{
				"Account": {
					Name: "Account",
					Role: ir.RoleEmbeddedStruct,
					Fields: []*ir.FieldDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
				},
			},
			Enums: map[string]*ir.EnumDef{
				"Status": {
					Name:   "Status",
					Values: []ir.EnumValueDef{{Name: "Active", SerializedAs: "active"}},
				},
			},
		}
		switch position {
		case "type":
			doc.Types["Account"].Comment = comment
		case "field":
			doc.Types["Account"].Fields[0].Comment = comment
		case "enum":
			doc.Enums["Status"].Comment = comment
		case "enumValue":
			doc.Enums["Status"].Values[0].Comment = comment
		}
		return doc
	}

	for _, tc := range refused {
		for _, pos := range []string{"type", "field", "enum", "enumValue"} {
			t.Run("refuse/"+pos+"/"+tc.name, func(t *testing.T) {
				_, err := Write(makeDoc(pos, tc.comment), FormatTS)
				if err == nil || !strings.Contains(err.Error(), "has no TypeScript authoring form") {
					t.Fatalf("Write(ts) of %s comment %q = %v, want refusal", pos, tc.comment, err)
				}
			})
		}
	}

	allowed := []struct {
		name    string
		comment string
	}{
		{"a rule between lines of text", "The state.\n\n---\n\nIts history."},
		{"a compact rule between lines of text", "The state.\n---\nIts history."},
		{"a dash in text", "Amount - in cents"},
		{"dashes in text", "Amount -- in cents --- or a refund"},
		{"a run on one side", "### Examples"},
		{"emphasis runs", "***Settled*** amounts only"},
		{"runs with no space", "===Accounts==="},
		{"ordinary multiline doc", "Line one.\nLine two."},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			schema := ir.NewSchema("fixture", ir.SchemaKindGeneral)
			schema.Types["Account"] = &ir.TypeDef{
				Name:    "Account",
				Owner:   "src/account.schema.ts",
				Role:    ir.RoleEmbeddedStruct,
				Comment: tc.comment,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Comment: tc.comment},
				},
			}
			schema.Enums["Status"] = &ir.EnumDef{
				Name:    "Status",
				Owner:   "fixture",
				Comment: tc.comment,
				Values:  []ir.EnumValueDef{{Name: "Active", SerializedAs: "active", Comment: tc.comment}},
			}
			if got, want := normalizeIR(t, writeAndReload(t, schema, FormatTS)), normalizeIR(t, schema); got != want {
				t.Fatalf("IR mismatch after TS round trip for %q\nwant:\n%s\ngot:\n%s", tc.comment, want, got)
			}
		})
	}
}
