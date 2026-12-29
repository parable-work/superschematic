package migrateplan

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// formulasCheckLine is a table whose total gives source, in the table form.
func formulasCheckLine(source string) string {
	text, err := json.Marshal(source)
	if err != nil {
		panic(err)
	}
	return `{
		"name": "shop-db", "kind": "DB",
		"scalars": {"Temporal.DateTime": {"name": "Temporal.DateTime", "languagePrimitive": "string"}},
		"types": {"Line": {"name": "Line", "role": "DBTable",
			"behaviors": [{"name": "Formulas", "implements": true, "config": {
				"permission": "lines.compute",
				"fields": {"total": {"from": ["quantity", "price", "at"], "source": ` + string(text) + `}}
			}}],
			"fields": [
				{"name": "id", "typeRef": {"name": "string"}, "required": true, "key": true},
				{"name": "quantity", "typeRef": {"name": "number"}, "required": true},
				{"name": "price", "typeRef": {"name": "number"}},
				{"name": "at", "typeRef": {"name": "Temporal.DateTime"}, "required": true},
				{"name": "total", "typeRef": {"name": "number"}}
			]}}
	}`
}

// A runtime environment's request, the one with layout, is refused for the
// type errors of its documents' sources, with the place each is at, which
// the runtime reports of the field (#1314). A plan of documents for
// anything else is of their tables alone.
func TestFormulasCheckRefusesARuntimeRequest(t *testing.T) {
	const wrong = "({ quantity, price }) =>\n  quantity * price"
	runtime := func(source, more string) string {
		return strings.TrimSuffix(request("null", formulasCheckLine(source)), "}") + `, "layout": true` + more + `}`
	}

	_, err := answer(t, runtime(wrong, ""))
	require.Error(t, err)
	response := ErrorResponse(err)
	assert.Equal(t, []RefusedSource{{Type: "Line", Field: "total", Line: 2, Column: 14, Message: "'price' is possibly 'undefined'."}}, response.Sources)
	line, err := response.JSON()
	require.NoError(t, err)
	assert.JSONEq(t, `{"version": 1,
		"error": "documents[0]: type Line: behavior Formulas config: fields: total's source, line 2, column 14: 'price' is possibly 'undefined'.",
		"sources": [{"type": "Line", "field": "total", "line": 2, "column": 14, "message": "'price' is possibly 'undefined'."}]}`, string(line))

	// What the handler hands is text where a generated server hands a
	// number.
	_, err = answer(t, runtime("({ quantity, at }) => at.startsWith('2026') ? quantity : 0", ""))
	require.NoError(t, err)

	// A refusal of anything else names no source.
	_, err = answer(t, strings.Replace(runtime("() => 1", ""), `"from": ["quantity"`, `"from": ["amount"`, 1))
	require.ErrorContains(t, err, "total reads amount")
	assert.Empty(t, ErrorResponse(err).Sources)

	_, err = answer(t, request("null", formulasCheckLine(wrong)))
	require.NoError(t, err)
}

// The documents a database already serves are not refused for a source the
// check would refuse now, so a publish that puts it right plans, and an
// export writes what is recorded.
func TestFormulasCheckLeavesWhatIsRecorded(t *testing.T) {
	const wrong, right = "({ quantity, price }) => quantity * price", "({ quantity, price = 0 }) => quantity * price"
	recorded, model, err := Documents(sources(formulasCheckLine(wrong)), "postgres", Env{})
	require.NoError(t, err)
	require.NotNil(t, recorded)
	from, err := model.CanonicalJSON()
	require.NoError(t, err)

	request := &Request{
		Dialect: "postgres", From: from, Layout: true, BehaviorImpact: true,
		Documents:     []json.RawMessage{json.RawMessage(formulasCheckLine(right))},
		FromDocuments: []json.RawMessage{json.RawMessage(formulasCheckLine(wrong))},
	}
	response, err := Answer(request, Env{})
	require.NoError(t, err)
	assert.Len(t, response.BehaviorImpact.Changes, 1)

	request.Documents, request.FromDocuments = request.FromDocuments, request.Documents
	_, err = Answer(request, Env{})
	require.Error(t, err)
	assert.Len(t, ErrorResponse(err).Sources, 1)

	files, err := Export(&Recorded{Service: "shop-db", Documents: []json.RawMessage{json.RawMessage(formulasCheckLine(wrong))}, Model: model}, Env{})
	require.NoError(t, err)
	assert.Contains(t, string(files["src/line.schema.ts"]), "quantity * price")
}
