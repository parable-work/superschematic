package loader

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func loadChecksFixture(t *testing.T, name string) *ir.Schema {
	t.Helper()
	schema, err := LoadService(filepath.Join("../internal/loader/tsreader/testdata/services", name))
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// checkLines writes each check of a type in one line: where it comes from,
// its name, what it reads and how that compares.
func checkLines(td *ir.TypeDef) []string {
	var lines []string
	for _, check := range td.Checks {
		line := check.Name + ":"
		for _, field := range check.Reads() {
			line += " " + field + "=" + string(check.Kinds[field])
		}
		if check.From != "" {
			line += " from " + check.From
		}
		lines = append(lines, line)
	}
	return lines
}

func wantCheckLines(t *testing.T, td *ir.TypeDef, want ...string) {
	t.Helper()
	if td == nil {
		t.Fatal("the schema has no such type")
	}
	if got := checkLines(td); !slices.Equal(got, want) {
		t.Errorf("%s holds the checks\n  %s\nwant\n  %s", td.Name, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// A table has the checks of the class it extends and its own, each with the
// kind of every field it reads; a relation read by its key's field is named
// by the relation.
func TestChecksOfATable(t *testing.T) {
	schema := loadChecksFixture(t, "fixture-checks-db")
	wantCheckLines(t, schema.Types["Grant"],
		"window: endsAt=time startsAt=time",
		"second_person: approver=id requester=id",
		"personal: member=id scope=text",
		"shared: member=id scope=text",
		"closing: closeReason=text closedAt=time closedByEmail=text",
		"days: validFrom=day validTill=day",
		"within_budget: budget=whole spent=whole",
		"seat_count: seats=whole",
		// A null in extra, a column that may be null, is stored as no value.
		"proof: createdFor=time extra=presence tags=presence token=presence",
	)
	wantCheckLines(t, schema.Types["GrantNote"], "said_or_linked: link=text text=text")
	for _, check := range schema.Types["Grant"].Checks {
		if check.Name == "proof" {
			if got := check.When.Fields["createdFor"].Gte.Literal; got != "2026-01-01T00:00:00.000Z" {
				t.Errorf("a moment is %v in the IR", got)
			}
		}
	}
}

// A view and an input take the checks of the table whose fields they hold,
// with the key's field in place of the relation, and keep one of their own.
func TestChecksOfAnInput(t *testing.T) {
	schema := loadChecksFixture(t, "fixture-checks-api")
	const table = "fixture-checks-db.Grant"
	wantCheckLines(t, schema.Types["GrantView"], "second_person: approverId=id requesterId=id from "+table)
	wantCheckLines(t, schema.Types["CreateGrantInput"],
		"reason_with_end: endsAt=time reason=text",
		"window: endsAt=time startsAt=time from "+table,
		"personal: memberId=id scope=text from "+table,
		"shared: memberId=id scope=text from "+table,
	)
	wantCheckLines(t, schema.Types["ProveGrantInput"], "proof: createdFor=time extra=presence tags=presence token=presence from "+table)
}

// A document and any JSON in a column that may be null have no value when
// they are null, in the table, in a view of it and in the body of an update,
// which clears the column with one (#1260).
func TestChecksReadANullAsTheColumnStoresIt(t *testing.T) {
	wantCheckLines(t, loadChecksFixture(t, "fixture-nulls-db").Types["Memo"],
		"coded_body: body=presence code=text", "linked_data: data=presence link=text")
	api := loadChecksFixture(t, "fixture-nulls-api")
	taken := []string{"coded_body: body=presence code=text from fixture-nulls-db.Memo", "linked_data: data=presence link=text from fixture-nulls-db.Memo"}
	wantCheckLines(t, api.Types["MemoView"], taken...)
	wantCheckLines(t, api.Types["MemoInput"], append([]string{"whole: body=presence code=text data=presence link=text"}, taken...)...)
}

// A table that declares no key has the class of a JSON shape, so an API that
// writes every operation by hand reads the database to tell which holds the
// null of a view's Generic.JSON: a column stores no value, and a shape does
// (#1260).
func TestChecksOfAViewOfATableWithNoKey(t *testing.T) {
	root := writeService(t, map[string]string{
		"links-db/schema.config.json": `{"name": "links-db", "kind": "DB", "outputs": {}}`,
		"links-db/src/index.ts":       `export * from "./links.schema";`,
		"links-db/src/links.schema.ts": `import { Generic } from "superscalar";
import { Nullable, check, jsonField } from "@superschematic/schema";

@check<Link>({ name: "linked_data", require: { hasValue: { allOrNone: ["url", "data"] } }, message: "Give both." })
export abstract class Link {
  url: Nullable<string>;
  data: Nullable<Generic.JSON>;
  shape: Nullable<Shape>;
}

@check<Shape>({ name: "shaped_data", require: { hasValue: { allOrNone: ["url", "data"] } }, message: "Give both." })
@jsonField
export abstract class Shape {
  url: Nullable<string>;
  data: Nullable<Generic.JSON>;
}
`,
		"links-api/schema.config.json": `{"name": "links-api", "kind": "API", "dependencies": [{"name": "links-db", "kind": "DB"}], "outputs": {}}`,
		"links-api/src/links.schema.ts": `import { Generic } from "superscalar";
import { Nullable, source } from "@superschematic/schema";
import { Authenticated, HttpMethod, rest } from "@superschematic/api";
import { Link, Shape } from "@schemas/links-db";

@source(Link)
export abstract class LinkInput {
  url: Nullable<string>;
  data: Nullable<Generic.JSON>;
}

@source(Shape)
export abstract class ShapeInput {
  url: Nullable<string>;
  data: Nullable<Generic.JSON>;
}

export class Links extends Authenticated {
  @rest(HttpMethod.POST, "links")
  addLink(input: LinkInput): boolean {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "shapes")
  addShape(input: ShapeInput): boolean {
    throw new Error("schema declaration only");
  }
}
`,
	})
	fixtures, err := filepath.Abs("../internal/loader/tsreader/testdata/services")
	if err != nil {
		t.Fatal(err)
	}
	config := strings.ReplaceAll(viewTSConfig(t), filepath.ToSlash(fixtures), filepath.ToSlash(root))
	for _, service := range []string{"links-db", "links-api"} {
		for name, text := range map[string]string{"tsconfig.json": config, "package.json": `{"name": "@schemas/` + service + `"}`} {
			if err := os.WriteFile(filepath.Join(root, service, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	api, err := LoadService(filepath.Join(root, "links-api"))
	if err != nil {
		t.Fatal(err)
	}
	wantCheckLines(t, api.Types["LinkInput"], "linked_data: data=presence url=text from links-db.Link")
	wantCheckLines(t, api.Types["ShapeInput"], "shaped_data: data=json url=text from links-db.Shape")
}

// loadChecks loads a table in the JSON form, with checks as given.
func loadChecks(t *testing.T, checks string) (*ir.Schema, error) {
	t.Helper()
	return loadChecksDocument(t, checksDocument(checks))
}

func loadChecksDocument(t *testing.T, document string) (*ir.Schema, error) {
	t.Helper()
	dir := writeService(t, map[string]string{
		"schema.config.json":     `{"name": "grants-db", "kind": "DB", "outputs": {}}`,
		"src/grants.schema.json": document,
	})
	return LoadService(dir)
}

func checksDocument(checks string) string {
	var scalars []string
	for name, primitive := range map[string]string{
		"Identity.UUID": "string", "Contact.Email": "string", "Network.Url": "string", "Temporal.Minutes": "number",
		"Temporal.Seconds": "number", "Temporal.Date": "string", "Temporal.DateTime": "string", "Generic.JSON": "object",
	} {
		scalars = append(scalars, `"`+name+`": { "name": "`+name+`", "languagePrimitive": "`+primitive+`" }`)
	}
	return `{
  "scalars": {` + strings.Join(scalars, ", ") + `},
  "enums": { "Level": { "name": "Level", "values": [
    { "name": "Read", "serializedAs": "read" }, { "name": "Write", "serializedAs": "write" }, { "name": "Own", "serializedAs": "own" } ] } },
  "types": {
    "Member": { "name": "Member", "role": "DBTable", "fields": [
      { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true } ] },
    "Team": { "name": "Team", "role": "DBTable", "fields": [
      { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true } ] },
    "Region": { "name": "Region", "role": "DBTable", "fields": [
      { "name": "code", "typeRef": { "name": "string" }, "required": true, "key": true } ] },
    "Grant": { "name": "Grant", "role": "DBTable", "checks": [` + checks + `], "fields": [
      { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
      { "name": "approver", "typeRef": { "name": "Member" }, "relation": { "type": "Member" } },
      { "name": "requester", "typeRef": { "name": "Member" }, "required": true, "relation": { "type": "Member" } },
      { "name": "team", "typeRef": { "name": "Team" }, "relation": { "type": "Team" } },
      { "name": "region", "typeRef": { "name": "Region" }, "required": true, "relation": { "type": "Region" } },
      { "name": "home", "typeRef": { "name": "string" }, "required": true },
      { "name": "stored", "typeRef": { "name": "Level" }, "required": true, "jsonField": true },
      { "name": "data", "typeRef": { "name": "Generic.JSON" }, "jsonField": true },
      { "name": "email", "typeRef": { "name": "Contact.Email" }, "required": true },
      { "name": "site", "typeRef": { "name": "Network.Url" }, "required": true },
      { "name": "wait", "typeRef": { "name": "Temporal.Minutes" }, "required": true },
      { "name": "rest", "typeRef": { "name": "Temporal.Seconds" }, "required": true },
      { "name": "from", "typeRef": { "name": "Temporal.Date" }, "required": true },
      { "name": "at", "typeRef": { "name": "Temporal.DateTime" }, "required": true },
      { "name": "open", "typeRef": { "name": "boolean" }, "required": true },
      { "name": "tags", "typeRef": { "name": "string", "isArray": true }, "required": true },
      { "name": "pin", "typeRef": { "name": "string" }, "required": true, "secret": true },
      { "name": "level", "typeRef": { "name": "Level" }, "required": true },
      { "name": "next", "typeRef": { "name": "Level" } },
      { "name": "ends", "typeRef": { "name": "Temporal.DateTime" } } ] }
  }
}`
}

// The build refuses a comparison that has no one answer, and says why.
func TestChecksTheBuildRefuses(t *testing.T) {
	check := func(body string) string {
		return `{ "name": "rule", "message": "It is so.", ` + body + ` }`
	}
	for _, tc := range []struct{ say, checks, want string }{
		{"a field that is not there", check(`"require": { "owner": { "isNull": false } }`), "Grant has no field of that name"},
		{"two people and a team", check(`"require": { "team": { "isNull": false, "ne": { "field": "requester" } } }`), "two fields compare when the scalar library says their types do"},
		{"minutes and seconds", check(`"require": { "wait": { "gt": { "field": "rest" } } }`), "Temporal.Seconds is no Temporal.Minutes"},
		{"a region by its code and an id", check(`"require": { "region": { "ne": { "field": "requester" } } }`), "two fields compare when the scalar library says their types do"},
		{"a member of an enum in JSON", check(`"require": { "stored": { "eq": "own" } }`), "stored holds Level, which has no one value to compare"},
		{"any JSON value", check(`"require": { "data": { "eq": "own" } }`), "data holds any JSON value, which no two databases compare the same way"},
		{"an email and an address", check(`"require": { "email": { "ne": { "field": "site" } } }`), "Network.Url is no Contact.Email"},
		{"a day and a time", check(`"require": { "from": { "lte": { "field": "at" } } }`), "Temporal.DateTime is no Temporal.Date"},
		{"an order of text", check(`"require": { "email": { "gt": "m@example.com" } }`), "which has no order here"},
		{"an order of true and false", check(`"require": { "open": { "gt": false } }`), "holds true or false, which has no order"},
		{"what a list holds", check(`"require": { "tags": { "eq": "a" } }`), "which has no one value to compare"},
		{"what a secret holds", check(`"require": { "pin": { "ne": "1234" } }`), "an error would tell what it holds"},
		{"half a minute", check(`"require": { "wait": { "gte": 0.5 } }`), "the field holds whole numbers"},
		{"a time without its offset", check(`"require": { "at": { "gte": "2026-01-01T00:00:00" } }`), "which is no moment"},
		{"a day that is none", check(`"require": { "from": { "gte": "2026-02-30" } }`), "which is no day"},
		{"what an empty end means", check(`"require": { "ends": { "gt": { "field": "at" } } }`), "an empty ends decides the answer"},
		{"one name twice", check(`"require": { "team": { "isNull": false } }`) + "," + check(`"require": { "ends": { "isNull": false } }`), "two checks of that name"},
		{"a test that is none", check(`"require": { "team": { "is": "x" } }`), "additional properties"},
		{"a bound of one field", check(`"require": { "wait": { "between": [1, 60] } }`), "wait: Validate<T, { min: 1, max: 60 }>"},
		{"a part of an enum", check(`"require": { "level": { "in": ["read", "write"] } }`), "level: Validate<Level, { in: [Level.Read, Level.Write] }>"},
		{"all but one member", check(`"require": { "level": { "ne": "own" } }`), "level: Validate<Level, { in: [Level.Read, Level.Write] }>"},
		{"a part of an enum, when it has a value", check(`"when": { "next": { "isNull": false } }, "require": { "next": { "eq": "own" } }`), "next: Validate<Level, { in: [Level.Own] }>"},
		{"a bound of one field, when it has a value", check(`"when": { "wait": { "isNull": false } }, "require": { "wait": { "gt": 0 } }`), "wait: Validate<T, { min: 1 }>"},
	} {
		_, err := loadChecks(t, tc.checks)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.say, err, tc.want)
		}
	}
}

// A check keeps every digit of a number that it reads from JSON or YAML, and
// has the nearest number that the field holds when that one is floating.
func TestChecksKeepTheDigitsOfANumber(t *testing.T) {
	for _, form := range []string{"json", "yaml"} {
		schema, err := LoadService(writeService(t, map[string]string{
			"schema.config.json": minimalConfig,
			"src/shares.schema." + form: `{
  "scalars": {
    "Generic.Decimal": { "name": "Generic.Decimal", "languagePrimitive": "string" },
    "Generic.Float64": { "name": "Generic.Float64", "languagePrimitive": "number" } },
  "types": { "Share": { "name": "Share", "role": "EmbeddedStruct",
    "checks": [{ "name": "known", "message": "There is no such share.",
      "require": { "exact": { "in": [0.1234567890123456789, 1] }, "about": { "in": [0.1234567890123456789, 1] } } }],
    "fields": [
      { "name": "exact", "typeRef": { "name": "Generic.Decimal" }, "required": true },
      { "name": "about", "typeRef": { "name": "Generic.Float64" }, "required": true } ] } }
}`,
		}))
		if err != nil {
			t.Fatalf("%s: %v", form, err)
		}
		fields := schema.Types["Share"].Checks[0].Require.Fields
		if got := fields["exact"].In[0]; got != json.Number("0.1234567890123456789") {
			t.Errorf("%s: a decimal compares with %v", form, got)
		}
		if got := fields["about"].In[0]; got != json.Number("0.12345678901234568") {
			t.Errorf("%s: a floating number compares with %v", form, got)
		}
	}
}

// A class keeps the checks of the one it extends, so no check of its own has
// the name of one of them.
func TestChecksKeepTheirName(t *testing.T) {
	extra := func(name string) string {
		return `"Extra": { "name": "Extra", "role": "DBTable", "extends": "Grant", "fields": [
      { "name": "team", "typeRef": { "name": "Team" }, "relation": { "type": "Team" }, "inheritedFrom": "Grant" },
      { "name": "ends", "typeRef": { "name": "Temporal.DateTime" }, "inheritedFrom": "Grant" } ], "checks": [
      { "name": "` + name + `", "message": "It is so.", "require": { "ends": { "isNull": false } } }] },
    "Member": {`
	}
	document := checksDocument(`{ "name": "rule", "message": "It is so.", "require": { "team": { "isNull": false } } }`)
	_, err := loadChecksDocument(t, strings.Replace(document, `"Member": {`, extra("rule"), 1))
	if want := "@check rule on Extra: Grant has a check of that name already"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("a check with the name of an inherited one: got %v, want %q", err, want)
	}
	schema, err := loadChecksDocument(t, strings.Replace(document, `"Member": {`, extra("has_an_end"), 1))
	if err != nil {
		t.Fatal(err)
	}
	wantCheckLines(t, schema.Types["Extra"], "rule: team=id", "has_an_end: ends=time")
}

// A condition reads allOf, anyOf and hasValue as its groups, so a type with a
// check has no field of these names.
func TestChecksReserveTheGroupsNames(t *testing.T) {
	document := checksDocument(`{ "name": "rule", "message": "It is so.", "require": { "team": { "isNull": false } } }`)
	for _, group := range ir.CheckGroups {
		_, err := loadChecksDocument(t, strings.Replace(document, `"name": "ends"`, `"name": "`+group+`"`, 1))
		if err == nil || !strings.Contains(err.Error(), "Grant has a @check and a field "+group+", the name of a group") {
			t.Errorf("a field named %s: got %v", group, err)
		}
	}
	if _, err := loadChecksDocument(t, strings.Replace(checksDocument(""), `"name": "ends"`, `"name": "hasValue"`, 1)); err != nil {
		t.Errorf("a type without a check may have a field of that name: %v", err)
	}
}

// One declaration gives one IR in JSON, with a value alone or as eq.
func TestChecksInTheDataForm(t *testing.T) {
	schema, err := loadChecks(t, `
      { "name": "second_person", "require": { "approverId": { "ne": { "field": "requesterId" } } }, "message": "Nobody approves their own access." },
      { "name": "open_for_a_team", "when": { "open": true }, "require": { "team": { "isNull": false }, "wait": { "between": [1, 60] } }, "message": "Choose a team." },
      { "name": "away", "require": { "region": { "ne": { "field": "home" } } }, "message": "Choose another region." },
      { "name": "one_of_both", "require": { "hasValue": { "exactlyOne": ["data", "ends"] } }, "message": "Give one of the two." }`)
	if err != nil {
		t.Fatal(err)
	}
	wantCheckLines(t, schema.Types["Grant"], "second_person: approver=id requester=id", "open_for_a_team: open=bool team=id wait=whole",
		// The key of a region is a text, so what names one compares with a text.
		"away: home=text region=text",
		// JSON's null in data is no value, whether or not JsonField is said too.
		"one_of_both: data=presence ends=time")
	raw, err := json.Marshal(schema.Types["Grant"].Checks[1].When)
	if err != nil || string(raw) != `{"open":{"eq":true}}` {
		t.Errorf("a value alone is %s, %v", raw, err)
	}
}
