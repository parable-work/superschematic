package migrateplan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/queryverify"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The documents of shop-db, a DB service in the data form, as format
// --to=json writes one per schema file: Order in one file, Customer in
// another.
const (
	orderDocument = `{
		"name": "shop-db", "kind": "DB",
		"types": {"Order": {"name": "Order", "role": "DBTable", "fields": [
			{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
			{"name": "total", "typeRef": {"name": "number"}, "required": true}
		]}}
	}`
	customerDocument = `{
		"name": "shop-db", "kind": "DB",
		"types": {"Customer": {"name": "Customer", "role": "DBTable", "fields": [
			{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
			{"name": "email", "typeRef": {"name": "string"}, "required": true, "unique": true}
		]}}
	}`
)

// orderWith is orderDocument with Order's total replaced by the fields
// given, each a field's JSON.
func orderWith(fields ...string) string {
	return `{
		"name": "shop-db", "kind": "DB",
		"types": {"Order": {"name": "Order", "role": "DBTable", "fields": [
			{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true}` + prefixed(fields) + `
		]}}
	}`
}

func prefixed(fields []string) string {
	var b strings.Builder
	for _, field := range fields {
		b.WriteString(", ")
		b.WriteString(field)
	}
	return b.String()
}

func sources(docs ...string) []Source {
	out := make([]Source, len(docs))
	for i, doc := range docs {
		out[i] = Source{Name: []string{"order.schema.json", "customer.schema.json", "third.schema.json"}[i], Data: []byte(doc)}
	}
	return out
}

func tableNames(model *sqlmigrate.Model) []string {
	var names []string
	for _, table := range model.Tables {
		names = append(names, table.Name)
	}
	return names
}

// TestDocumentsMergeOneDatabasesFiles: the documents of one DB service's
// schema files merge into its schema, as a load of its directory merges
// them, and resolve to the model of both files' tables.
func TestDocumentsMergeOneDatabasesFiles(t *testing.T) {
	for _, dialect := range []sqlmigrate.Dialect{sqlmigrate.Postgres, sqlmigrate.SQLite} {
		schema, model, err := Documents(sources(orderDocument, customerDocument), dialect, Env{})
		require.NoError(t, err, dialect)
		assert.Equal(t, "shop-db", schema.Name)
		assert.Contains(t, schema.Types, "Order")
		assert.Contains(t, schema.Types, "Customer")
		assert.Equal(t, "shop-db", model.Service)
		assert.Equal(t, dialect, model.Dialect)
		assert.ElementsMatch(t, []string{"customer", "order"}, tableNames(model))
	}
}

// TestLoadRefusesWhatIsNotOneDatabasesDocuments: each refusal names the
// document and what is wrong with it.
func TestLoadRefusesWhatIsNotOneDatabasesDocuments(t *testing.T) {
	for _, tc := range []struct {
		name string
		docs []string
		want string
	}{
		{"no documents", nil, "no schema documents: a plan from documents takes every schema document of one DB service"},
		{"not JSON", []string{`{"name": "shop-db",`}, "not a schema document: order.schema.json: unexpected end of JSON input"},
		{"not the data form", []string{`{"name": "shop-db", "kind": "DB", "tables": {}}`}, "not a schema document: order.schema.json"},
		{"a field the IR does not have", []string{orderWith(`{"name": "note", "typeRef": {"name": "string"}, "colour": "red"}`)}, "not a schema document: order.schema.json"},
		{"one definition, with no service", []string{`{"name": "Order", "role": "DBTable", "fields": [{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true}]}`}, "order.schema.json: the document names no service (name) or no kind (kind)"},
		{"no kind", []string{`{"name": "shop-db", "types": {}}`}, "order.schema.json: the document names no service (name) or no kind (kind)"},
		{"two services", []string{orderDocument, strings.Replace(customerDocument, `"shop-db"`, `"crm-db"`, 1)}, "order.schema.json is a document of shop-db, and customer.schema.json of crm-db: a plan from documents takes one DB service's documents"},
		{"two kinds", []string{orderDocument, `{"name": "shop-db", "kind": "General", "types": {}}`}, "order.schema.json names the kind DB, and customer.schema.json the kind General"},
		{"no database", []string{`{"name": "shop-api", "kind": "API", "types": {}}`}, "shop-api is of kind API, which has no database; plan a DB service's documents"},
		{"another service's type", []string{`{"name": "shop-db", "kind": "DB", "imports": [{"package": "@schemas/shop-common", "types": ["Money"]}], "types": {}}`}, "order.schema.json: the document imports Money from @schemas/shop-common; a plan from documents takes one DB service's documents and resolves no other service"},
		{"a type the documents do not declare", []string{orderWith(`{"name": "customer", "typeRef": {"name": "Customer"}, "required": true, "relation": {"type": "Customer"}}`)}, "Customer"},
	} {
		_, err := Load(sources(tc.docs...), sqlmigrate.Postgres, Env{})
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), tc.want, tc.name)
	}
}

// TestDocumentsRefuseQueriesOnPostgres: a Postgres plan prepares a
// service's queries on its new model (D86), which a plan from documents
// does not, so it refuses documents that declare one. SQLite prepares
// none.
func TestDocumentsRefuseQueriesOnPostgres(t *testing.T) {
	doc := `{
		"name": "ledger-db", "kind": "DB",
		"types": {
			"Line": {"name": "Line", "role": "DBTable", "fields": [
				{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
				{"name": "amount", "typeRef": {"name": "number"}, "required": true}
			]},
			"TotalsParams": {"name": "TotalsParams", "role": "EmbeddedStruct", "fields": [
				{"name": "least", "typeRef": {"name": "number"}, "required": true}
			]},
			"TotalsRow": {"name": "TotalsRow", "role": "EmbeddedStruct", "fields": [
				{"name": "total", "typeRef": {"name": "number"}, "required": true}
			]},
			"Totals": {"name": "Totals", "role": "Query", "query": {
				"name": "totals", "params": "TotalsParams", "row": "TotalsRow",
				"sql": "SELECT SUM(amount) AS total FROM line WHERE amount >= :least"
			}}
		}
	}`
	_, _, err := Documents(sources(doc), sqlmigrate.Postgres, Env{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ledger-db declares queries (@query), which a Postgres plan prepares on the new model first (D86) and a plan from documents does not: plan the service directory")
}

// TestPlanFromTheModelItselfIsEmpty: a plan from the model the documents
// resolve to has no step, and starts and ends at the same hash.
func TestPlanFromTheModelItselfIsEmpty(t *testing.T) {
	for _, dialect := range []sqlmigrate.Dialect{sqlmigrate.Postgres, sqlmigrate.SQLite} {
		_, model, err := Documents(sources(orderDocument, customerDocument), dialect, Env{})
		require.NoError(t, err)
		plan, err := Plan(sources(customerDocument, orderDocument), model, dialect, nil, Env{})
		require.NoError(t, err, dialect)
		assert.Empty(t, plan.Steps, dialect)
		assert.Equal(t, plan.From, plan.To, dialect)
		assert.Empty(t, plan.Hazards(), dialect)
	}
}

// TestPlanChecksTheModel: the model a plan starts from is the database's,
// of the documents' service in the dialect planned.
func TestPlanChecksTheModel(t *testing.T) {
	_, model, err := Documents(sources(orderDocument), sqlmigrate.Postgres, Env{})
	require.NoError(t, err)

	other := *model
	other.Service = "crm-db"
	_, err = Plan(sources(orderDocument), &other, sqlmigrate.Postgres, nil, Env{})
	require.Error(t, err)
	assert.Equal(t, "from: the model is crm-db's, not shop-db's", err.Error())

	_, err = Plan(sources(orderDocument), model, sqlmigrate.SQLite, nil, Env{})
	require.Error(t, err)
	assert.Equal(t, "from: the model is for postgres, not sqlite", err.Error())

	future := *model
	future.Version = sqlmigrate.ModelVersion + 1
	_, err = Plan(sources(orderDocument), &future, sqlmigrate.Postgres, nil, Env{})
	require.Error(t, err)
	assert.Equal(t, "from: model version 2; this compiler reads version 1", err.Error())
}

// TestReadSources: a stream holds the documents one JSON value after
// another, as format --to=json --stdout prints them file after file.
func TestReadSources(t *testing.T) {
	got, err := ReadSources(strings.NewReader(orderDocument+"\n"+customerDocument+"\n"), "stdin")
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "stdin #1", got[0].Name)
	assert.Equal(t, "stdin #2", got[1].Name)
	_, _, err = Documents(got, sqlmigrate.Postgres, Env{})
	require.NoError(t, err)

	_, err = ReadSources(strings.NewReader(" \n"), "stdin")
	require.Error(t, err)
	assert.Equal(t, "stdin holds no schema document", err.Error())

	_, err = ReadSources(strings.NewReader(orderDocument+"\n{"), "stdin")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stdin #2: not JSON: unexpected EOF")
}

// request is a plan request for shop-db from the documents given, with the
// model members as from.
func request(from string, docs ...string) string {
	raw := make([]string, len(docs))
	copy(raw, docs)
	fromMember := ""
	if from != "" {
		fromMember = `, "from": ` + from
	}
	return `{"version": 1, "dialect": "postgres", "documents": [` + strings.Join(raw, ", ") + `]` + fromMember + `}`
}

func answer(t *testing.T, body string) (*Response, error) {
	t.Helper()
	req, err := ReadRequest(strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	return Answer(req, Env{})
}

// TestAnswer: a request names the model it plans from, or null for an
// empty database; the response holds the plan as --out writes it, its
// hazards, and the ids of those of a failOn class that allow does not
// name.
func TestAnswer(t *testing.T) {
	first, err := answer(t, request("null", orderDocument))
	require.NoError(t, err)
	var plan sqlmigrate.Plan
	require.NoError(t, json.Unmarshal(first.Plan, &plan))
	assert.Empty(t, plan.From, "null is an empty database")
	assert.NotEmpty(t, plan.Steps)
	canonical, err := plan.CanonicalJSON()
	require.NoError(t, err)
	assert.Equal(t, string(canonical), string(first.Plan), "the plan is its canonical JSON")
	assert.Empty(t, first.Refused)

	// The next version drops total and adds amount: a destructive drop,
	// refused until allowed, or no drop at all when it is a rename.
	next := orderWith(`{"name": "amount", "typeRef": {"name": "number"}, "required": true}`)
	from := string(plan.ToModel)
	const drop = "destructive:table/order/column/total"
	for _, tc := range []struct {
		extra   string
		refused []string
		hazard  bool
	}{
		{``, nil, true},
		{`, "failOn": ["destructive"]`, []string{drop}, true},
		{`, "failOn": ["destructive"], "allow": ["` + drop + `"]`, nil, true},
		// amount is required with no default: the previous servers do not
		// write it, and adding it fails on a table with rows.
		{`, "failOn": ["all"], "allow": ["` + drop + `"]`, []string{"compat:table/order/column/amount", "data-dependent:table/order/column/amount"}, true},
		{`, "failOn": ["destructive"], "renames": ["order.total=order.amount"]`, nil, false},
	} {
		body := strings.TrimSuffix(request(from, next), "}") + tc.extra + "}"
		response, err := answer(t, body)
		require.NoError(t, err, tc.extra)
		assert.Equal(t, tc.refused, response.Refused, tc.extra)
		var ids []string
		for _, hazard := range response.Hazards {
			ids = append(ids, hazard.ID)
		}
		if tc.hazard {
			assert.Contains(t, ids, drop, tc.extra)
		} else {
			assert.NotContains(t, ids, drop, tc.extra)
		}
		var next sqlmigrate.Plan
		require.NoError(t, json.Unmarshal(response.Plan, &next))
		assert.Equal(t, plan.To, next.From, "the plan starts from the model given")
	}

	// The model a plan ends at, planned again, is an empty plan.
	again, err := answer(t, request(from, orderDocument))
	require.NoError(t, err)
	var empty sqlmigrate.Plan
	require.NoError(t, json.Unmarshal(again.Plan, &empty))
	assert.Empty(t, empty.Steps)
	assert.Equal(t, empty.From, empty.To)
	assert.Empty(t, again.Hazards)
}

// TestAnswerRefuses: what a request gets wrong is refused by name, before
// any plan is made.
func TestAnswerRefuses(t *testing.T) {
	_, model, err := Documents(sources(orderDocument), sqlmigrate.Postgres, Env{})
	require.NoError(t, err)
	modelJSON, err := model.CanonicalJSON()
	require.NoError(t, err)
	from := string(modelJSON)

	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"empty", ``, "the request is empty: want a JSON object with version, dialect, documents and from"},
		{"not JSON", `{"version": 1,`, "not a plan request (unexpected EOF)"},
		{"two values", request("null", orderDocument) + ` {}`, "not a plan request: more than one JSON value"},
		{"an unknown member", `{"version": 1, "dialect": "postgres", "documents": [], "from": null, "rename": []}`, `not a plan request (json: unknown field "rename")`},
		{"another version", `{"version": 2, "dialect": "postgres", "documents": [], "from": null}`, "request version 2; this compiler reads version 1"},
		{"no dialect", `{"version": 1, "documents": [], "from": null}`, "the request names no dialect (dialect): want postgres or sqlite"},
		{"another dialect", `{"version": 1, "dialect": "mysql", "documents": [], "from": null}`, `dialect "mysql": want postgres or sqlite`},
		{"no model", request("", orderDocument), "the request names no model to plan from (from): give the model the database recorded, as superschematic-migrate status --model prints it, or null for an empty database"},
		{"not a model", request(`{"version": 1, "tables": 3}`, orderDocument), "from: not a model (json: cannot unmarshal number"},
		{"a member a model does not have", request(`{"version": 1, "dialect": "postgres", "service": "shop-db", "sequences": []}`, orderDocument), `from: not a model (json: unknown field "sequences")`},
		{"another service's model", request(strings.Replace(from, `"shop-db"`, `"crm-db"`, 1), orderDocument), "from: the model is crm-db's, not shop-db's"},
		{"another dialect's model", strings.Replace(request(from, orderDocument), `"dialect": "postgres", "documents"`, `"dialect": "sqlite", "documents"`, 1), "from: the model is for postgres, not sqlite"},
		{"no documents", request("null"), "no schema documents: a plan from documents takes every schema document of one DB service"},
		{"a malformed document", request("null", `{"name": "shop-db", "kind": "DB", "types": {"Order": 3}}`), "not a schema document: documents[0]"},
		{"a bad rename", strings.TrimSuffix(request("null", orderDocument), "}") + `, "renames": ["order.total=amount"]}`, `renames: rename "order.total=amount": want old=new for a table`},
		{"a bad class", strings.TrimSuffix(request("null", orderDocument), "}") + `, "failOn": ["oops"]}`, `failOn: "oops" is not a hazard class: want destructive, blocking, compat, data-dependent, copy-table, api-breaking, history, raw-sql, or all`},
		{"a bad id", strings.TrimSuffix(request("null", orderDocument), "}") + `, "allow": ["table/order"]}`, `allow: "table/order" is not a hazard id: want <class>:<subject>, as the plan lists it`},
		{"a rename of nothing", strings.TrimSuffix(request("null", orderDocument), "}") + `, "renames": ["order.total=order.amount"]}`, "--rename order.total=order.amount"},
	} {
		_, err := answer(t, tc.body)
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), tc.want, tc.name)
	}
}

// TestAnswerLayout: a request with layout gets, beside its plan, the layout
// document a runtime handler serves the documents' tables through (D117):
// every table, Order and Customer, each with its key and its own columns,
// in canonical JSON; a request without it gets none.
func TestAnswerLayout(t *testing.T) {
	without, err := answer(t, request("null", orderDocument, customerDocument))
	require.NoError(t, err)
	assert.Nil(t, without.Layout)
	line, err := without.JSON()
	require.NoError(t, err)
	assert.NotContains(t, string(line), `"layout"`)

	body := strings.TrimSuffix(request("null", orderDocument, customerDocument), "}") + `, "layout": true}`
	response, err := answer(t, body)
	require.NoError(t, err)
	canonical, err := ir.CanonicalJSON(response.Layout)
	require.NoError(t, err)
	assert.Equal(t, string(canonical), string(response.Layout), "the layout is its canonical JSON")
	var layout struct {
		Types map[string]struct {
			Table string `json:"table"`
			Key   struct {
				Column string `json:"column"`
				Type   string `json:"type"`
			} `json:"key"`
			Own []struct {
				Field  string `json:"field"`
				Column string `json:"column"`
			} `json:"own"`
			Uses []json.RawMessage `json:"uses"`
		} `json:"types"`
	}
	require.NoError(t, json.Unmarshal(response.Layout, &layout))
	require.Len(t, layout.Types, 2)
	customer := layout.Types["Customer"]
	assert.Equal(t, "customer", customer.Table)
	assert.Equal(t, "id", customer.Key.Column)
	assert.Equal(t, "string", customer.Key.Type)
	require.Len(t, customer.Own, 1)
	assert.Equal(t, "email", customer.Own[0].Column)
	assert.Empty(t, customer.Uses)
	line, err = response.JSON()
	require.NoError(t, err)
	assert.Contains(t, string(line), `"layout":{"types":`)
}

// TestAnswerLayoutCarriesAnAudience: a request with layout whose documents
// hold a table that declares @audience plans the columns, indexes and
// triggers a build writes, and its layout carries each of the audience's
// columns as the row's own, which the runtime handler holds a caller to
// (D156, #1325).
func TestAnswerLayoutCarriesAnAudience(t *testing.T) {
	const noteDocument = `{
		"name": "shop-db", "kind": "DB",
		"scalars": {"Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string", "typeMappings": {"sql": "UUID"}}},
		"types": {"Note": {"name": "Note", "role": "DBTable", "audience": {"owner": "owner"%s}, "fields": [
			{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
			{"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true}
		]}}
	}`
	layoutOf := func(audience string) (*Response, []string, error) {
		body := strings.TrimSuffix(request("null", orderDocument, fmt.Sprintf(noteDocument, audience)), "}") + `, "layout": true}`
		response, err := answer(t, body)
		if err != nil {
			return nil, nil, err
		}
		var layout struct {
			Types map[string]struct {
				Own []struct{ Field, Column, Type string } `json:"own"`
			} `json:"types"`
		}
		require.NoError(t, json.Unmarshal(response.Layout, &layout))
		own := []string{}
		for _, column := range layout.Types["Note"].Own {
			own = append(own, column.Field+" "+column.Column+" "+column.Type)
		}
		return response, own, nil
	}

	response, own, err := layoutOf("")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"owner owner Identity.UUID",
		"audience audience string",
		"audienceNamed audience_named Identity.UUID",
		"agentAccess agent_access string",
		"effectiveAudience effective_audience Identity.UUID",
		"effectiveAgents effective_agents string",
	}, own)
	assert.Contains(t, string(response.Plan), "CREATE TRIGGER")
	assert.Contains(t, string(response.Plan), "effective_audience")

	_, own, err = layoutOf(`, "levels": ["read", "comment", "edit"], "sharePermission": "note.share"`)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"audienceEveryone audience_everyone string",
		"audienceComment audience_comment Identity.UUID",
		"effectiveComment effective_comment Identity.UUID",
		"audienceEdit audience_edit Identity.UUID",
		"effectiveEdit effective_edit Identity.UUID",
	}, own[6:])
}

// TestResponseJSON: a response is one line of JSON, its plan's bytes as
// they are, with no HTML escaping, and empty lists rather than none; an
// error's response holds the error alone.
func TestResponseJSON(t *testing.T) {
	plan := json.RawMessage(`{"steps":[{"statements":["CHECK (\"total\" >= 0 AND \"note\" <> '')"]}]}`)
	line, err := (&Response{Plan: plan}).JSON()
	require.NoError(t, err)
	assert.Equal(t, `{"version":1,"plan":`+string(plan)+`,"hazards":[],"refused":[]}`+"\n", string(line))
	assert.Equal(t, 1, bytes.Count(line, []byte("\n")))

	line, err = ErrorResponse(assert.AnError).JSON()
	require.NoError(t, err)
	assert.Equal(t, `{"version":1,"error":"`+assert.AnError.Error()+`"}`+"\n", string(line))
}

// TestSQLConfigViewOwnerSourceSchemaAndSidecars verifies optional SQL settings
// (viewOwner, sourceSchema), registered sidecar documents, and composite
// defaults in Load, Model, and Request/Answer.
func TestSQLConfigViewOwnerSourceSchemaAndSidecars(t *testing.T) {
	projDoc := `{
		"name": "shop-db", "kind": "DB",
		"types": {
			"Address": {"name": "Address", "role": "EmbeddedStruct", "fields": [
				{"name": "city", "typeRef": {"name": "string"}, "required": true}
			]},
			"Order": {"name": "Order", "role": "DBTable", "fields": [
				{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
				{"name": "total", "typeRef": {"name": "number"}, "required": true},
				{"name": "shipping", "typeRef": {"name": "Address"}, "required": true, "jsonField": true, "platformDefault": "Address"}
			]},
			"OrderSummary": {
				"name": "OrderSummary", "role": "Projection",
				"projection": {"name": "order_summary", "pool": "analytics", "source": "Order", "migration": "20260101000000"},
				"fields": [
					{"name": "id", "typeRef": {"name": "string"}, "required": true},
					{"name": "total", "typeRef": {"name": "number"}, "required": true}
				]
			}
		}
	}`

	reg := registry.New(naming.Default())
	require.NoError(t, generator.RegisterCore(reg))
	require.NoError(t, reg.RegisterDocument(registry.DocumentSpec{
		Name:   "manifest",
		Kinds:  []string{"DB"},
		Schema: json.RawMessage(`{"type":"object","required":["replicas"],"properties":{"replicas":{"type":"integer"}}}`),
	}))
	reg.Finalize()

	env := Env{
		Registry: reg,
		SQL: &SQLConfig{
			ViewOwner:    "shop_view_owner",
			SourceSchema: "shop",
		},
		Sidecars: map[string]json.RawMessage{
			"manifest": json.RawMessage(`{ "replicas": 2 }`),
		},
		CompositeDefaults: map[string]json.RawMessage{
			"Address": json.RawMessage(`{"city":"Seattle"}`),
		},
	}

	schema, model, err := Documents(sources(projDoc), sqlmigrate.Postgres, env)
	require.NoError(t, err)
	require.Contains(t, schema.Documents, "manifest")
	assert.Equal(t, `{"replicas":2}`, string(schema.Documents["manifest"]))
	require.Contains(t, schema.CompositeDefaults, "Address")
	assert.Equal(t, `{"city":"Seattle"}`, schema.CompositeDefaults["Address"].CanonicalJSON)

	require.Len(t, model.Views, 1)
	assert.Equal(t, "shop_view_owner", model.Views[0].Owner)
	assert.Contains(t, strings.Join(model.Views[0].Definition, "\n"), `FROM shop."order"`)

	var shippingDefault string
	for _, tbl := range model.Tables {
		if tbl.Name == "order" {
			for _, col := range tbl.Columns {
				if col.Name == "shipping" {
					shippingDefault = col.Default
				}
			}
		}
	}
	assert.Contains(t, shippingDefault, `Seattle`, "composite default should appear on shipping column")

	// Invalid viewOwner is refused by sqlgen.
	_, _, err = Documents(sources(projDoc), sqlmigrate.Postgres, Env{
		SQL:               &SQLConfig{ViewOwner: "bad; DROP ROLE postgres"},
		CompositeDefaults: env.CompositeDefaults,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outputs.sql.viewOwner")

	// Unregistered sidecar is refused.
	_, err = Load(sources(orderDocument), sqlmigrate.Postgres, Env{
		Registry: reg,
		Sidecars: map[string]json.RawMessage{"unknown": json.RawMessage(`{}`)},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `sidecar "unknown" is not a registered document`)

	// Request JSON carries sql, sidecars, and compositeDefaults.
	reqBody := `{
		"version": 1,
		"dialect": "postgres",
		"documents": [` + projDoc + `],
		"from": null,
		"sql": {"viewOwner": "shop_view_owner", "sourceSchema": "shop"},
		"sidecars": {"manifest": {"replicas": 3}},
		"compositeDefaults": {"Address": {"city": "Portland"}}
	}`
	req, err := ReadRequest(strings.NewReader(reqBody))
	require.NoError(t, err)
	resp, err := Answer(req, Env{Registry: reg})
	require.NoError(t, err)
	assert.Contains(t, string(resp.Plan), `FROM shop.\"order\"`)
	assert.Contains(t, string(resp.Plan), `SET LOCAL ROLE shop_view_owner`)
	assert.Contains(t, string(resp.Plan), `Portland`)

	// Per-pool viewOwners overrides viewOwner for the matching pool in migrateplan.
	overrideBody := `{
		"version": 1,
		"dialect": "postgres",
		"documents": [` + projDoc + `],
		"from": null,
		"sql": {"viewOwner": "shop_view_owner", "viewOwners": {"analytics": "analytics_view_owner"}, "sourceSchema": "shop"},
		"compositeDefaults": {"Address": {"city": "Portland"}}
	}`
	overrideReq, err := ReadRequest(strings.NewReader(overrideBody))
	require.NoError(t, err)
	overrideResp, err := Answer(overrideReq, Env{Registry: reg})
	require.NoError(t, err)
	assert.Contains(t, string(overrideResp.Plan), `SET LOCAL ROLE analytics_view_owner`)
}

// TestCrossServiceDependencies verifies resolving cross-service dependency
// documents in Load, Model, Documents, and Request/Answer.
func TestCrossServiceDependencies(t *testing.T) {
	commonDoc := `{
		"name": "shop-common", "kind": "General",
		"enums": {
			"OrderStatus": {
				"name": "OrderStatus",
				"values": [{"name": "OPEN"}, {"name": "PAID"}]
			}
		},
		"types": {
			"Money": {
				"name": "Money", "role": "EmbeddedStruct",
				"fields": [
					{"name": "cents", "typeRef": {"name": "number"}, "required": true},
					{"name": "currency", "typeRef": {"name": "string"}, "required": true}
				]
			}
		}
	}`
	dbDoc := `{
		"name": "shop-db", "kind": "DB",
		"imports": [{"package": "@schemas/shop-common", "types": ["OrderStatus", "Money"]}],
		"types": {
			"Order": {
				"name": "Order", "role": "DBTable",
				"fields": [
					{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
					{"name": "status", "typeRef": {"name": "OrderStatus"}, "required": true, "default": "OPEN"},
					{"name": "price", "typeRef": {"name": "Money"}, "required": true}
				]
			}
		}
	}`

	env := Env{
		Dependencies: map[string][]Source{
			"shop-common": {{Name: "common.schema.json", Data: []byte(commonDoc)}},
		},
	}
	schema, model, err := Documents(sources(dbDoc), sqlmigrate.Postgres, env)
	require.NoError(t, err)
	assert.Equal(t, "shop-db", schema.Name)
	assert.Contains(t, tableNames(model), "order")

	// Via Request JSON.
	reqBody := `{
		"version": 1,
		"dialect": "postgres",
		"documents": [` + dbDoc + `],
		"dependencies": {"shop-common": [` + commonDoc + `]},
		"from": null
	}`
	resp, err := answer(t, reqBody)
	require.NoError(t, err)
	assert.NotEmpty(t, resp.Plan)

	// Missing imported type in dependency is refused.
	badImportDoc := strings.Replace(dbDoc, `"Money"`, `"MissingType"`, 1)
	_, err = Load(sources(badImportDoc), sqlmigrate.Postgres, env)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "imported type MissingType is not declared by dependency service shop-common")

	// Cross-kind rule still holds: DB cannot reference an API service.
	apiDep := `{"name": "shop-api", "kind": "API", "types": {"Money": {"name": "Money", "role": "APIView", "fields": [{"name": "cents", "typeRef": {"name": "number"}, "required": true}]}}}`
	dbImportingAPI := `{
		"name": "shop-db", "kind": "DB",
		"imports": [{"package": "@schemas/shop-api", "types": ["Money"]}],
		"types": {"Order": {"name": "Order", "role": "DBTable", "fields": [
			{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
			{"name": "price", "typeRef": {"name": "Money"}, "required": true}
		]}}
	}`
	_, err = Load(sources(dbImportingAPI), sqlmigrate.Postgres, Env{
		Dependencies: map[string][]Source{
			"shop-api": {{Name: "api.schema.json", Data: []byte(apiDep)}},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot reference types from API service")
}

// TestPostgresQueryPreparation verifies Postgres @query preparation via
// Env.QueryCheck (passing when Postgres describes matching types and failing
// with the query's problems when Postgres refuses or mismatches).
func TestPostgresQueryPreparation(t *testing.T) {
	doc := `{
		"name": "ledger-db", "kind": "DB",
		"types": {
			"Line": {"name": "Line", "role": "DBTable", "fields": [
				{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
				{"name": "amount", "typeRef": {"name": "number"}, "required": true}
			]},
			"TotalsParams": {"name": "TotalsParams", "role": "EmbeddedStruct", "fields": [
				{"name": "least", "typeRef": {"name": "number"}, "required": true}
			]},
			"TotalsRow": {"name": "TotalsRow", "role": "EmbeddedStruct", "fields": [
				{"name": "total", "typeRef": {"name": "number"}, "required": false}
			]},
			"Totals": {"name": "Totals", "role": "Query", "query": {
				"name": "totals", "params": "TotalsParams", "row": "TotalsRow",
				"sql": "SELECT SUM(amount) AS total FROM line WHERE amount >= :least"
			}}
		}
	}`

	var captured queryverify.Document
	goodEnv := Env{
		QueryCheck: &QueryCheck{
			Describe: func(_ context.Context, qdoc queryverify.Document) (*queryverify.Result, error) {
				captured = qdoc
				return &queryverify.Result{
					Version: queryverify.DescribeVersion,
					Statements: []queryverify.Description{
						{
							ID: "totals/0",
							Params: []queryverify.Type{
								{Type: "double precision", Name: "float8"},
							},
							Columns: []queryverify.Column{
								{Name: "total", Type: queryverify.Type{Type: "double precision", Name: "float8"}},
							},
						},
					},
				}, nil
			},
		},
	}

	schema, model, err := Documents(sources(doc), sqlmigrate.Postgres, goodEnv)
	require.NoError(t, err)
	assert.Equal(t, "ledger-db", schema.Name)
	assert.Contains(t, tableNames(model), "line")
	assert.Contains(t, captured.DDL, `CREATE TABLE`)
	require.Len(t, captured.Statements, 1)
	assert.Equal(t, "totals/0", captured.Statements[0].ID)

	// Postgres refusal fails Documents naming the query problem.
	badEnv := Env{
		QueryCheck: &QueryCheck{
			Describe: func(_ context.Context, _ queryverify.Document) (*queryverify.Result, error) {
				return &queryverify.Result{
					Version: queryverify.DescribeVersion,
					Statements: []queryverify.Description{
						{ID: "totals/0", Error: `column "amount" does not exist`},
					},
				}, nil
			},
		},
	}
	_, _, err = Documents(sources(doc), sqlmigrate.Postgres, badEnv)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `the queries of ledger-db do not hold against its model`)
	assert.Contains(t, err.Error(), `column "amount" does not exist`)
}

// TestReaderSchemasEmitAPIBreakingHazards verifies that supplying reader
// schemas (via Env.Readers, Env.ReaderSchemas, or Request.Readers) emits
// api-breaking hazards when a migration drops a column a reader's @source view
// reads.
func TestReaderSchemasEmitAPIBreakingHazards(t *testing.T) {
	readerDoc := `{
		"name": "shop-api", "kind": "API",
		"imports": [{"package": "@schemas/shop-db", "types": ["Order"]}],
		"types": {
			"OrderView": {
				"name": "OrderView", "role": "APIView",
				"source": {"target": "shop-db.Order"},
				"fields": [
					{"name": "id", "typeRef": {"name": "string"}, "required": true},
					{"name": "total", "typeRef": {"name": "number"}, "required": true}
				]
			}
		}
	}`

	_, fromModel, err := Documents(sources(orderDocument), sqlmigrate.Postgres, Env{})
	require.NoError(t, err)
	nextDoc := orderWith(`{"name": "amount", "typeRef": {"name": "number"}, "required": true}`)

	plan, err := Plan(sources(nextDoc), fromModel, sqlmigrate.Postgres, nil, Env{
		Readers: [][]Source{{{Name: "order-view.schema.json", Data: []byte(readerDoc)}}},
	})
	require.NoError(t, err)
	const wantHazard = "api-breaking:table/order/column/total@shop-api/OrderView.total"
	var hazardIDs []string
	for _, h := range plan.Hazards() {
		hazardIDs = append(hazardIDs, h.ID)
	}
	assert.Contains(t, hazardIDs, wantHazard)

	// Same via Request JSON with failOn: ["api-breaking"].
	fromJSON, err := fromModel.CanonicalJSON()
	require.NoError(t, err)
	reqBody := `{
		"version": 1,
		"dialect": "postgres",
		"documents": [` + nextDoc + `],
		"from": ` + string(fromJSON) + `,
		"readers": [[` + readerDoc + `]],
		"failOn": ["api-breaking"]
	}`
	resp, err := answer(t, reqBody)
	require.NoError(t, err)
	assert.Equal(t, []string{wantHazard}, resp.Refused)

	// A DB service is refused as a reader.
	_, err = Plan(sources(nextDoc), fromModel, sqlmigrate.Postgres, nil, Env{
		Readers: [][]Source{sources(orderDocument)},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reader shop-db is of kind DB; a reader is an API or General service")
}

// TestDefaultRowRulePermissionInPlan verifies that default_row_rule_permission
// in Naming.SQL and outputs.sql.defaultRowRulePermission in Env.SQL both emit
// security_barrier <table>_row_rule views in Postgres migration plans, with
// Env.SQL taking precedence over Naming.SQL.
func TestDefaultRowRulePermissionInPlan(t *testing.T) {
	names := naming.Default()
	names.SQL.DefaultRowRulePermission = "app.data.read"
	plan, err := Plan(sources(orderDocument), nil, sqlmigrate.Postgres, nil, Env{Naming: names})
	require.NoError(t, err)

	var foundView bool
	for _, step := range plan.Steps {
		if step.Subject == "view/order_row_rule" && step.Phase == sqlmigrate.Expand {
			foundView = true
			sqlText := strings.Join(step.Statements, "\n")
			assert.Contains(t, sqlText, "WITH (security_barrier = true)")
			assert.Contains(t, sqlText, "'app.data.read'")
		}
	}
	assert.True(t, foundView, "expected expand step creating view/order_row_rule")

	// Per-service Env.SQL.DefaultRowRulePermission overrides Naming.SQL.
	overridePlan, err := Plan(sources(orderDocument), nil, sqlmigrate.Postgres, nil, Env{
		Naming: names,
		SQL:    &SQLConfig{DefaultRowRulePermission: "orders.read"},
	})
	require.NoError(t, err)
	var foundOverride bool
	for _, step := range overridePlan.Steps {
		if step.Subject == "view/order_row_rule" {
			foundOverride = true
			sqlText := strings.Join(step.Statements, "\n")
			assert.Contains(t, sqlText, "'orders.read'")
			assert.NotContains(t, sqlText, "'app.data.read'")
		}
	}
	assert.True(t, foundOverride, "expected view/order_row_rule with overridden permission")
}

// TestAnswerLayoutCarriesAQueuedAudience: the layout of a table whose
// audience a queue passes down holds the queue's statements and the
// statement that resolves a batch of its rows, each in the request's
// dialect alone, as the generated worker runs them (#1325); one of a
// schema with no such feature holds none.
func TestAnswerLayoutCarriesAQueuedAudience(t *testing.T) {
	const folders = `{
		"name": "shop-db", "kind": "DB",
		"scalars": {"Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string", "typeMappings": {"sql": "UUID"}}},
		"types": {
			"Resolving": {"name": "Resolving", "role": "EmbeddedStruct", "queue": {}, "fields": []},
			"Folder": {"name": "Folder", "role": "DBTable", "audience": {"owner": "owner"}, "fields": [
				{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
				{"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true}
			]},
			"Page": {"name": "Page", "role": "DBTable", "audience": {"owner": "owner", "inheritFrom": "folder", "queue": "Resolving"}, "fields": [
				{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
				{"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
				{"name": "folder", "typeRef": {"name": "Folder"}, "relation": {"type": "Folder"}}
			]}
		}
	}`
	for dialect, want := range map[string]struct{ clock, bound string }{
		"postgres": {"now()", "$1"},
		"sqlite":   {"strftime(", "?1"},
	} {
		t.Run(dialect, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"version": 1, "dialect": dialect, "from": nil, "layout": true, "documents": []json.RawMessage{json.RawMessage(folders)}})
			require.NoError(t, err)
			response, err := answer(t, string(body))
			require.NoError(t, err)
			var layout struct {
				Types    map[string]json.RawMessage `json:"types"`
				Features struct {
					Queues map[string]struct {
						Table            string            `json:"table"`
						Statements       map[string]string `json:"statements"`
						SQLiteStatements json.RawMessage   `json:"sqliteStatements"`
					} `json:"queues"`
					Audiences map[string]struct{ Queue, Resolve string } `json:"audiences"`
				} `json:"features"`
			}
			require.NoError(t, json.Unmarshal(response.Layout, &layout))
			assert.ElementsMatch(t, []string{"Folder", "Page"}, slices.Collect(maps.Keys(layout.Types)))
			queue := layout.Features.Queues["Resolving"]
			assert.Equal(t, "resolving_queue", queue.Table)
			assert.Contains(t, queue.Statements["claim"], want.clock)
			assert.Nil(t, queue.SQLiteStatements)
			require.Len(t, layout.Features.Audiences, 1)
			assert.Equal(t, "Resolving", layout.Features.Audiences["Page"].Queue)
			assert.Contains(t, layout.Features.Audiences["Page"].Resolve, want.bound)
		})
	}

	response, err := answer(t, strings.TrimSuffix(request("null", orderDocument), "}")+`, "layout": true}`)
	require.NoError(t, err)
	assert.NotContains(t, string(response.Layout), `"features"`)
}

// ticketsDocument declares every feature of a row runtime mode serves
// (#1325), with more of Ticket's own members.
func ticketsDocument(members string) string {
	return `{
		"name": "desk-db", "kind": "DB",
		"scalars": {"Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string", "typeMappings": {"sql": "UUID"}}},
		"types": {
			"Indexing": {"name": "Indexing", "role": "EmbeddedStruct", "queue": {}, "fields": []},
			"Cleared": {"name": "Cleared", "role": "EmbeddedStruct", "queue": {}, "fields": []},
			"Released": {"name": "Released", "role": "EmbeddedStruct", "queue": {}, "fields": []},
			"Ticket": {"name": "Ticket", "role": "DBTable", ` + members + `, "fields": [
				{"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true},
				{"name": "title", "typeRef": {"name": "string"}, "required": true}
			]}
		}
	}`
}

// TestAnswerLayoutCarriesTheFeaturesOfARow: the layout of a table with a
// search, references and files holds the definition a build's Rust
// repositories read of each, with the queues the runtime reads, in the
// request's dialect.
func TestAnswerLayoutCarriesTheFeaturesOfARow(t *testing.T) {
	document := ticketsDocument(`"searchable": {"title": "title", "queue": "Indexing"}, "rowReferences": {"cleared": "Cleared", "maxPerRow": 7}, "attachments": {"released": "Released", "mediaTypes": ["image/*"]}`)
	for _, dialect := range []string{"postgres", "sqlite"} {
		t.Run(dialect, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"version": 1, "dialect": dialect, "from": nil, "layout": true, "documents": []json.RawMessage{json.RawMessage(document)}})
			require.NoError(t, err)
			response, err := answer(t, string(body))
			require.NoError(t, err)
			var layout struct {
				Types    map[string]json.RawMessage `json:"types"`
				Features struct {
					Queues      map[string]json.RawMessage `json:"queues"`
					Searchables map[string]struct{ Queue, Index string }
					References  struct {
						Holders map[string]struct {
							Table     string `json:"table"`
							MaxPerRow int    `json:"maxPerRow"`
						} `json:"holders"`
						Targets map[string]json.RawMessage `json:"targets"`
					} `json:"references"`
					Cleared     map[string]string `json:"cleared"`
					Attachments struct {
						Holders map[string]struct {
							Table            string   `json:"table"`
							MediaTypes       []string `json:"mediaTypes"`
							VerifyMagicBytes bool     `json:"verifyMagicBytes"`
						} `json:"holders"`
					} `json:"attachments"`
					Released []string `json:"released"`
				} `json:"features"`
			}
			require.NoError(t, json.Unmarshal(response.Layout, &layout))
			features := layout.Features
			assert.Equal(t, []string{"Ticket"}, slices.Collect(maps.Keys(layout.Types)))
			assert.ElementsMatch(t, []string{"Indexing", "Cleared", "Released"}, slices.Collect(maps.Keys(features.Queues)))
			assert.Equal(t, "Indexing", features.Searchables["Ticket"].Queue)
			assert.Contains(t, features.References.Holders["Ticket"].Table, "ticket_references")
			assert.Equal(t, 7, features.References.Holders["Ticket"].MaxPerRow)
			assert.Contains(t, features.References.Targets, "Ticket")
			assert.Len(t, features.References.Targets, 1)
			assert.Equal(t, map[string]string{"Ticket": "Cleared"}, features.Cleared)
			assert.Contains(t, features.Attachments.Holders["Ticket"].Table, "ticket_attachments")
			assert.Equal(t, []string{"image/*"}, features.Attachments.Holders["Ticket"].MediaTypes)
			assert.True(t, features.Attachments.Holders["Ticket"].VerifyMagicBytes)
			assert.Equal(t, []string{"Released"}, features.Released)
		})
	}
}

// TestAnswerLayoutRefusesFilesOfAProcessor: runtime mode runs no file
// processor, so a publish of files one makes something of is refused, by
// the member that asks for it, and one of none is not.
func TestAnswerLayoutRefusesFilesOfAProcessor(t *testing.T) {
	for member, wants := range map[string]bool{
		`"sanitize": {"stripExif": true}`:      true,
		`"derivatives": {"blurhash": true}`:    true,
		`"sanitize": {"maxImagePixels": 1000}`: false,
	} {
		document := ticketsDocument(`"searchable": {"title": "title", "queue": "Indexing"}, "rowReferences": {"cleared": "Cleared"}, "attachments": {"released": "Released", ` + member + `}`)
		_, err := answer(t, strings.TrimSuffix(request("null", document), "}")+`, "layout": true}`)
		if wants {
			require.ErrorContains(t, err, "file processor", member)
		} else {
			require.NoError(t, err, member)
		}
	}
}
