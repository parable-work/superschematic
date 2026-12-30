package loader

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// formulasCheckCase is a formula field of the ledger the tests below load:
// its type, what it reads, a source that is right and one that is not, with
// the error the check gives it.
type formulasCheckCase struct {
	field, typeName string
	from            []string
	good, bad       string
	// at is where in bad the error is, and why what it says.
	at, why string
	// overridable and function make a field a caller may write over, and one
	// that names its function.
	overridable, function bool
	// dataForm is a field only a JSON service writes: the TypeScript type of
	// a config names a relation, and not the key it is stored as.
	dataForm bool
}

const formulasCheckTier = `"gold" | "silver"`

// formulasCheckCases reads an input of every kind (#1312, #1315).
var formulasCheckCases = []formulasCheckCase{
	// Own fields.
	{field: "doubled", typeName: "number", from: []string{"quantity"},
		good: "({ quantity }) => quantity * 2",
		bad:  "({ quantity }) => quantity.trim()",
		at:   "1, column 28", why: "Property 'trim' does not exist on type 'number'."},
	{field: "priced", typeName: "number", from: []string{"quantity", "unitPrice"},
		good: "({ quantity, unitPrice }) => unitPrice === undefined ? null : quantity * unitPrice",
		bad:  "({ quantity, unitPrice }) =>\n  quantity * unitPrice",
		at:   "2, column 14", why: "'unitPrice' is possibly 'undefined'."},
	{field: "tagged", typeName: "string", from: []string{"tags"},
		good: "({ tags }) => tags.join()",
		bad:  "({ tags }) => tags",
		at:   "1, column 15", why: "Type 'string[]' is not assignable to type 'string'."},
	{field: "described", typeName: "string", from: []string{"details", "extra"},
		good: "({ details, extra }) => details.color + (details.size ?? '') + extra.any.thing",
		bad:  "({ details, extra }) => extra.any.thing + details.colour",
		at:   "1, column 51", why: "Property 'colour' does not exist on type '{ color: string; size?: number | null | undefined; }'. Did you mean 'color'?"},
	{field: "owned", typeName: "string", from: []string{"customerId"}, dataForm: true,
		good: "({ customerId = '' }) => customerId.slice(0, 8)",
		bad:  "({ customerId }) => customerId.slice(0, 8)",
		at:   "1, column 21", why: "'customerId' is possibly 'undefined'."},
	{field: "cost", typeName: "number", from: []string{"price"},
		good: "({ price }) => Number(price)",
		bad:  "({ price }) => price.toFixed(2)",
		at:   "1, column 22", why: "Property 'toFixed' does not exist on type 'string | number'."},
	// A path, whose relation may not be set.
	{field: "greeting", typeName: "string", from: []string{"customer.tier"},
		good: "(row) => row['customer.tier'] === 'gold' ? 'Dear' : 'Hi'",
		bad:  "(row) => row['customer.tier'] === 'platinum' ? 'Dear' : 'Hi'",
		at:   "1, column 10", why: "This comparison appears to be unintentional because the types '" + formulasCheckTier + " | undefined' and '\"platinum\"' have no overlap."},
	// Sets: a sum and a count give a number, a max of no rows none, and a
	// list the fields named.
	{field: "folded", typeName: "number", from: []string{"amounts", "largest"},
		good: "({ amounts, largest = 0 }) => amounts - largest",
		bad:  "({ amounts, largest }) => amounts - largest",
		at:   "1, column 37", why: "'largest' is possibly 'undefined'."},
	{field: "listed", typeName: "number", from: []string{"items"},
		good: "({ items }) => items.reduce((sum, item) => sum + item.amount * (item.share ?? 1), 0)",
		bad:  "({ items }) => items.reduce((sum, item) => sum + item.amount * item.share, 0)",
		at:   "1, column 64", why: "'item.share' is possibly 'undefined'."},
	// The row a lookup finds, and the row before.
	{field: "converted", typeName: "number", from: []string{"quantity", "unit.value"},
		good: "(row) => row.quantity * (row['unit.value'] ?? 1)",
		bad:  "(row) => row.quantity * row['unit.value']",
		at:   "1, column 25", why: "Object is possibly 'undefined'."},
	{field: "balance", typeName: "number", from: []string{"quantity", "previous.balance"},
		good: "(row) => row.quantity + (row['previous.balance'] ?? 0)",
		bad:  "(row) => row.quantity + row['previous.balance']",
		at:   "1, column 25", why: "Object is possibly 'undefined'."},
	// Another formula of the row: a value where its source always gives one,
	// and none where that source may, where a caller may write none over it,
	// and where a function the build does not read gives it.
	{field: "chained", typeName: "number", from: []string{"doubled"},
		good: "({ doubled }) => doubled + 1",
		bad:  "({ doubled }) => doubled.length",
		at:   "1, column 26", why: "Property 'length' does not exist on type 'number'."},
	{field: "chainedMaybe", typeName: "number", from: []string{"priced"},
		good: "({ priced }) => priced ?? 0",
		bad:  "({ priced }) => priced + 1",
		at:   "1, column 17", why: "'priced' is possibly 'undefined'."},
	{field: "written", typeName: "number", from: []string{"quantity"}, overridable: true,
		good: "({ quantity }) => quantity"},
	{field: "chainedWritten", typeName: "number", from: []string{"written"},
		good: "({ written = 0 }) => written + 1",
		bad:  "({ written }) => written + 1",
		at:   "1, column 18", why: "'written' is possibly 'undefined'."},
	{field: "named", typeName: "number", from: []string{"quantity"}, function: true},
	{field: "chainedNamed", typeName: "number", from: []string{"named"},
		good: "({ named = 0 }) => named + 1",
		bad:  "({ named }) => named + 1",
		at:   "1, column 16", why: "'named' is possibly 'undefined'."},
	// What the field takes.
	{field: "grade", typeName: "Tier", from: []string{"quantity"},
		good: "({ quantity }) => quantity > 2 ? 'gold' : 'silver'",
		bad:  "({ quantity }) => { if (quantity > 2) return 'gold'; return 'bronze'; }",
		at:   "1, column 61", why: "Type '\"bronze\"' is not assignable to type '" + formulasCheckTier + "'."},
	{field: "ends", typeName: "Temporal.DateTime", from: []string{"at"},
		good: "({ at }) => at",
		bad:  "({ at }) => String(at)",
		at:   "1, column 13", why: "Type 'string' is not assignable to type 'number'."},
	{field: "charged", typeName: "Finance.Money", from: []string{"quantity"},
		good: "({ quantity }) => quantity * 100",
		bad:  "({ quantity }) => (quantity * 100).toFixed(0)",
		at:   "1, column 19", why: "Type 'string' is not assignable to type 'number'."},
	// What no formula has.
	{field: "stamped", typeName: "number", from: []string{"quantity"},
		good: "({ quantity }) => Math.max(quantity, 1)",
		bad:  "({ quantity }) => quantity + Date.now()",
		at:   "1, column 30", why: "Cannot find name 'Date'. The sandbox a formula runs in does not have it."},
	// TypeScript.
	{field: "typed", typeName: "number", from: []string{"quantity", "unitPrice"},
		good: "({ quantity, unitPrice }: { quantity: number; unitPrice?: number }): number => quantity * (unitPrice ?? 0)",
		bad:  "({ quantity, unitPrice }: { quantity: number; unitPrice?: number }): string => `${quantity * (unitPrice ?? 0)}`",
		at:   "1, column 70", why: "Type 'string' is not assignable to type 'number'."},
}

// formulasCheckFields is the fields of the ledger's Formulas config, each
// with the source pick gives.
func formulasCheckFields(pick func(formulasCheckCase) string) map[string]any {
	fields := map[string]any{}
	for _, one := range formulasCheckCases {
		field := map[string]any{"from": one.from}
		if one.function {
			field["function"] = "entries." + one.field
		} else {
			field["source"] = pick(one)
		}
		if one.overridable {
			field["overridable"] = true
		}
		fields[one.field] = field
	}
	return fields
}

// formulasCheckConfig is the ledger's Formulas config with fields.
func formulasCheckConfig(fields map[string]any) map[string]any {
	return map[string]any{
		"permission": "entries.compute",
		"sets": map[string]any{
			"amounts": map[string]any{"schema": "Item", "link": "entry", "fold": "sum", "field": "amount"},
			"largest": map[string]any{"schema": "Item", "link": "entry", "fold": "max", "field": "amount"},
			"items":   map[string]any{"schema": "Item", "link": "entry", "fields": []any{"amount", "share"}},
		},
		"lookups": map[string]any{"unit": map[string]any{"schema": "Rate", "key": map[string]any{"currency": "currency"}}},
		"before":  map[string]any{"previous": "place"},
		"fields":  fields,
	}
}

// formulasCheckTypeScript is the ledger as a TypeScript DB service.
func formulasCheckTypeScript(t *testing.T, fields map[string]any) string {
	t.Helper()
	fields = maps.Clone(fields)
	for _, one := range formulasCheckCases {
		if one.dataForm {
			delete(fields, one.field)
		}
	}
	config, err := json.Marshal(formulasCheckConfig(fields))
	if err != nil {
		t.Fatal(err)
	}
	var formulas strings.Builder
	for _, one := range formulasCheckCases {
		fmt.Fprintf(&formulas, "  %s?: %s;\n", one.field, one.typeName)
	}
	return writeService(t, map[string]string{
		"schema.config.json": `{"name": "ledger-db", "kind": "DB", "outputs": {}}`,
		"tsconfig.json":      viewTSConfig(t),
		"src/ledger.schema.ts": `import { Finance, Generic, Identity, Temporal } from "superscalar";
import { AutoGenerate, Constants, Formulas, JsonField, Ordered, Relation, jsonField, key, unique } from "@superschematic/db";

export enum Tier {
  Gold = "gold",
  Silver = "silver",
}

@jsonField
export abstract class Details {
  color: string;
  size?: number;
}

export abstract class Customer {
  @key
  id: AutoGenerate<Identity.UUID>;
  tier: Tier;
}

export abstract class Rate implements Constants<Rate, { fields: ["note"] }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  currency: string;
  value: number;
  note?: string;
}

export abstract class Item implements Constants<Item, { fields: ["sku"] }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  entry: Relation<Entry>;
  sku?: string;
  amount: number;
  share?: number;
}

export abstract class Entry implements Formulas<Entry, ` + string(config) + `> {
  @key
  id: AutoGenerate<Identity.UUID>;
  customer?: Relation<Customer>;
  currency: string;
  place: Ordered;
  quantity: number;
  unitPrice?: number;
  price: Generic.Decimal;
  at: Temporal.DateTime;
  tags: string[];
  @jsonField
  details: JsonField<Details>;
  extra: Generic.JSON;
` + formulas.String() + `}
`,
	})
}

// formulasCheckJSON is the ledger as a JSON DB service.
func formulasCheckJSON(t *testing.T, fields map[string]any) string {
	t.Helper()
	field := func(name, typeName string, more ...string) map[string]any {
		ref := map[string]any{"name": typeName}
		out := map[string]any{"name": name, "typeRef": ref}
		for _, one := range more {
			switch one {
			case "list":
				ref["isArray"] = true
			case "relation":
				out["relation"] = map[string]any{"type": typeName}
			default:
				out[one] = true
			}
		}
		return out
	}
	id := field("id", "Identity.UUID", "required", "key", "autoGenerated")
	constant := func(name string) map[string]any {
		return map[string]any{"name": "Constants", "implements": true, "config": map[string]any{"fields": []any{name}}}
	}
	entry := []any{
		id, field("customer", "Customer", "relation"), field("currency", "string", "required"),
		field("quantity", "number", "required"), field("unitPrice", "number"), field("price", "Generic.Decimal", "required"),
		field("at", "Temporal.DateTime", "required"), field("tags", "string", "list", "required"),
		field("details", "Details", "jsonField", "required"), field("extra", "Generic.JSON", "required"),
	}
	for _, one := range formulasCheckCases {
		entry = append(entry, field(one.field, one.typeName))
	}
	scalars := map[string]any{}
	for name, primitive := range map[string]string{"Identity.UUID": "string", "Temporal.DateTime": "string", "Generic.JSON": "string", "Generic.Decimal": "number", "Finance.Money": "number"} {
		scalars[name] = map[string]any{"name": name, "languagePrimitive": primitive}
	}
	document, err := json.Marshal(map[string]any{
		"name": "ledger-db", "kind": "DB", "scalars": scalars,
		"enums": map[string]any{"Tier": map[string]any{"name": "Tier", "values": []any{
			map[string]any{"name": "Gold", "serializedAs": "gold"}, map[string]any{"name": "Silver", "serializedAs": "silver"},
		}}},
		"types": map[string]any{
			"Details":  map[string]any{"name": "Details", "role": "EmbeddedStruct", "jsonField": true, "fields": []any{field("color", "string", "required"), field("size", "number")}},
			"Customer": map[string]any{"name": "Customer", "role": "DBTable", "fields": []any{id, field("tier", "Tier", "required")}},
			"Rate": map[string]any{"name": "Rate", "role": "DBTable", "behaviors": []any{constant("note")}, "fields": []any{
				id, field("currency", "string", "required", "unique"), field("value", "number", "required"), field("note", "string"),
			}},
			"Item": map[string]any{"name": "Item", "role": "DBTable", "behaviors": []any{constant("sku")}, "fields": []any{
				id, field("entry", "Entry", "relation", "required"), field("sku", "string"), field("amount", "number", "required"), field("share", "number"),
			}},
			"Entry": map[string]any{"name": "Entry", "role": "DBTable", "fields": entry, "behaviors": []any{
				map[string]any{"name": "Formulas", "implements": true, "config": formulasCheckConfig(fields)},
				map[string]any{"name": "Ordered", "field": "place", "config": map[string]any{}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return writeService(t, map[string]string{
		"schema.config.json":     `{"name": "ledger-db", "kind": "DB", "outputs": {}}`,
		"src/ledger.schema.json": string(document),
	})
}

// A build type-checks each source against what a server hands it (#1314),
// in a TypeScript service and a JSON one alike: a source of every kind of
// input that is right loads, and each that is wrong is reported with its
// table, its field and its place in the source, all of them at once.
func TestFormulasCheckLoadsAndRefuses(t *testing.T) {
	good := formulasCheckFields(func(one formulasCheckCase) string { return one.good })
	bad := func(one formulasCheckCase) string {
		// The formulas that others read stay right, so each error is one
		// source's own.
		if one.bad == "" || slices.Contains([]string{"doubled", "priced", "balance"}, one.field) {
			return one.good
		}
		return one.bad
	}
	for form, write := range map[string]func(*testing.T, map[string]any) string{
		"src/ledger.schema.ts":   formulasCheckTypeScript,
		"src/ledger.schema.json": formulasCheckJSON,
	} {
		t.Run(form, func(t *testing.T) {
			if _, err := LoadService(write(t, good)); err != nil {
				t.Fatalf("LoadService of sources that are right: %v", err)
			}

			_, err := LoadService(write(t, formulasCheckFields(bad)))
			got := formulasCheckMessages(t, err)
			for _, one := range formulasCheckCases {
				if bad(one) == one.good || one.function || one.dataForm && strings.HasSuffix(form, ".ts") {
					continue
				}
				want := fmt.Sprintf("%s: type Entry: behavior Formulas config: fields: %s's source, line %s: %s", form, one.field, one.at, one.why)
				if !slices.Contains(got, want) {
					t.Errorf("no error %q among\n%s", want, strings.Join(got, "\n"))
				}
				got = slices.DeleteFunc(got, func(line string) bool { return line == want })
			}
			if len(got) > 0 {
				t.Errorf("errors no source has:\n%s", strings.Join(got, "\n"))
			}

			for _, field := range []string{"doubled", "priced", "balance"} {
				at := slices.IndexFunc(formulasCheckCases, func(one formulasCheckCase) bool { return one.field == field })
				one := formulasCheckCases[at]
				_, err := LoadService(write(t, formulasCheckFields(func(other formulasCheckCase) string {
					if other.field == field {
						return one.bad
					}
					return other.good
				})))
				if want := fmt.Sprintf("fields: %s's source, line %s: %s", field, one.at, one.why); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("LoadService = %v, want an error containing %q", err, want)
				}
			}
		})
	}
}

// formulasCheckMessages are the lines of the diagnostics err joins, each of
// which holds its place in a source.
func formulasCheckMessages(t *testing.T, err error) []string {
	t.Helper()
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("LoadService = %v, want the sources' errors", err)
	}
	var out []string
	for _, one := range joined.Unwrap() {
		found, ok := one.(*verify.Diagnostic)
		if !ok || found.Source == nil || found.Source.Type != "Entry" {
			t.Errorf("%v holds no place in a source", one)
		}
		out = append(out, one.Error())
	}
	return out
}

// Runtime mode hands a source a date-time as its text and a decimal as a
// number, and a generated server a date-time as epoch milliseconds: each
// check holds a source to its own host's (#1314). An option leaves the
// sources of a schema that is already served unchecked.
func TestFormulasCheckIsOfItsHost(t *testing.T) {
	load := func(field, source string, opts ...Option) error {
		t.Helper()
		fields := formulasCheckFields(func(one formulasCheckCase) string { return one.good })
		fields[field] = map[string]any{"from": []any{"tags", "at", "price"}, "source": source}
		_, err := LoadService(formulasCheckJSON(t, fields), opts...)
		return err
	}
	const text, instant = "({ at }) => at.slice(0, 10)", "({ at }) => String(at + 1000)"
	const fixed = "({ price }) => price.toFixed(2)"
	const day, noon = "({ at }) => Number(at) + 86400000", "({ at }) => `${String(at).slice(0, 10)}T12:00:00Z`"
	for _, one := range []struct {
		name, field, source string
		opts                []Option
		want                string
	}{
		{"text at a build", "tagged", text, nil, "line 1, column 16: Property 'slice' does not exist on type 'number'."},
		{"text at a publish", "tagged", text, []Option{WithRuntimeFormulas()}, ""},
		{"an instant at a build", "tagged", instant, nil, ""},
		{"a decimal at a build", "tagged", fixed, nil, "line 1, column 22: Property 'toFixed' does not exist on type 'string | number'."},
		{"a decimal at a publish", "tagged", fixed, []Option{WithRuntimeFormulas()}, ""},
		{"a date-time given as a number at a build", "ends", day, nil, ""},
		{"a date-time given as a number at a publish", "ends", day, []Option{WithRuntimeFormulas()}, "line 1, column 13: Type 'number' is not assignable to type 'string'."},
		{"a date-time given as text at a build", "ends", noon, nil, "line 1, column 13: Type 'string' is not assignable to type 'number'."},
		{"a date-time given as text at a publish", "ends", noon, []Option{WithRuntimeFormulas()}, ""},
		{"unchecked", "tagged", text, []Option{WithUncheckedFormulas()}, ""},
		{"no source that parses, unchecked", "tagged", "({", []Option{WithUncheckedFormulas()}, ""},
	} {
		t.Run(one.name, func(t *testing.T) {
			err := load(one.field, one.source, one.opts...)
			if one.want == "" && err != nil || one.want != "" && (err == nil || !strings.Contains(err.Error(), one.want)) {
				t.Errorf("LoadService = %v, want %q", err, one.want)
			}
		})
	}
}

// Every fixture and example whose formulas give their source is right by
// the check, and one that fails to parse is reported once, with its place.
func TestFormulasCheckFixtures(t *testing.T) {
	schema, err := LoadService(filepath.FromSlash("../internal/loader/tsreader/testdata/services/fixture-formulas-db"))
	if err != nil {
		t.Fatal(err)
	}
	if sources := verify.FormulaSources(schema, map[string]*ir.EnumDef{}, verify.GeneratedHost); len(sources) != 7 {
		t.Errorf("the fixture gives %d sources, want 7", len(sources))
	}
	fields := formulasCheckFields(func(one formulasCheckCase) string {
		if one.field == "tagged" {
			return "({ tags }) => tags.join("
		}
		return one.good
	})
	got := formulasCheckMessages(t, func() error { _, err := LoadService(formulasCheckJSON(t, fields)); return err }())
	want := "src/ledger.schema.json: type Entry: behavior Formulas config: fields: tagged's source, line 1, column 25: "
	if len(got) != 1 || !strings.HasPrefix(got[0], want) {
		t.Errorf("got %q, want one error that starts %q", got, want)
	}
}
