package rules

import (
	"encoding/json"
	"errors"
	"testing"
)

// formulasGoDouble doubles the input its source names, fails a source named
// "bad" and has no engine for "gone".
type formulasGoDouble struct{}

type formulasGoThrew struct{}

func (formulasGoThrew) Error() string                    { return "threw: no" }
func (formulasGoThrew) FormulaFailure() (string, string) { return "threw", "no" }

func (formulasGoDouble) Evaluate(source string, inputs json.RawMessage) (json.RawMessage, error) {
	switch source {
	case "bad":
		return nil, formulasGoThrew{}
	case "gone":
		return nil, errors.New("no memory")
	case "none":
		return json.RawMessage(`null`), nil
	case "inputs":
		return inputs, nil
	}
	var given map[string]*int
	if err := json.Unmarshal(inputs, &given); err != nil {
		return nil, err
	}
	if given[source] == nil {
		return json.RawMessage(`"absent"`), nil
	}
	return json.Marshal(*given[source] * 2)
}

// What pending lists is computed in its order, as the Rust hosts compute it
// (runtime/engine/rust/rules/src/formulas.rs).
func TestFormulasGoWhatPendingListsIsComputedInItsOrder(t *testing.T) {
	for name, c := range map[string]struct{ items, want string }{
		"a chain reads what was computed before it": {
			items: `[{"field":"a","source":"n","inputs":{"n":2},"awaits":[],"failed":[]},
				{"field":"b","source":"a","inputs":{"a":9},"awaits":["a"],"failed":[]},
				{"field":"c","source":"none","inputs":{},"awaits":[],"failed":[]},
				{"field":"d","source":"c","inputs":{"c":1},"awaits":["c"],"failed":[]}]`,
			want: `{"basis":"b","values":{"a":4,"b":8,"c":null,"d":"absent"},"errors":{}}`,
		},
		"an input keeps its place and its text": {
			items: `[{"field":"b","source":"n","inputs":{"n":1},"awaits":[],"failed":[]},
				{"field":"c","source":"none","inputs":{},"awaits":[],"failed":[]},
				{"field":"e","source":"n","inputs":{"n":3},"awaits":[],"failed":[]},
				{"field":"d","source":"inputs","inputs":{"z":1.50,"b":9,"c":3,"a":12345678901234567890},"awaits":["b","c","e"],"failed":[]}]`,
			want: `{"basis":"b","values":{"b":2,"c":null,"e":6,"d":{"z":1.50,"b":2,"a":12345678901234567890,"e":6}},"errors":{}}`,
		},
		"a field that waits, one whose host failed and one that names its function are left": {
			items: `[{"field":"a","source":"previous.a","inputs":{},"awaits":["previous.a"],"failed":[]},
				{"field":"b","source":"gone","inputs":{},"awaits":[],"failed":[]},
				{"field":"c","source":"b","inputs":{},"awaits":["b"],"failed":[]},
				{"field":"d","function":"f","inputs":{},"awaits":[],"failed":[]}]`,
		},
		"a failure is an error of its class": {
			items: `[{"field":"a","source":"bad","inputs":{},"awaits":[],"failed":[]},
				{"field":"b","source":"n","inputs":{},"awaits":[],"failed":["a"]}]`,
			want: `{"basis":"b","values":{},"errors":{"a":{"class":"threw","message":"no"}}}`,
		},
		"a failed input owes a settle": {
			items: `[{"field":"b","source":"n","inputs":{},"awaits":[],"failed":["a"]}]`,
			want:  `{"basis":"b","values":{},"errors":{}}`,
		},
	} {
		var listed pendingFormulas
		if err := json.Unmarshal([]byte(`{"basis":"b","items":`+c.items+`}`), &listed); err != nil {
			t.Fatal(err)
		}
		params, err := listed.settle(formulasGoDouble{})
		if err != nil || string(params) != c.want {
			t.Errorf("%s: the settle is %s, %v; want %s", name, params, err, c.want)
		}
	}
}

// A process has one evaluator, which every Host without its own takes, but
// for the host of a settle's own commands.
func TestFormulasGoTheFirstEvaluatorOfAProcessHolds(t *testing.T) {
	t.Cleanup(func() { processSettling.Store(nil) })
	if held := (Host{}).settling(); held != nil {
		t.Fatalf("a host settles with %+v before any is given", held)
	}
	if !SettleFormulasWith(formulasGoDouble{}, "lines-api/Formulas") {
		t.Fatal("the first evaluator is not taken")
	}
	if SettleFormulasWith(formulasGoDouble{}, "other-api/Formulas") {
		t.Error("a second evaluator is taken")
	}
	if held := (Host{}).settling(); held == nil || held.Caller.Subject != "lines-api/Formulas" || len(held.Caller.Permissions) != 0 {
		t.Errorf("a host settles with %+v", held)
	}
	own := &FormulaSettling{Runner: formulasGoDouble{}, Caller: Caller{Subject: "own"}}
	if held := (Host{Formulas: own}).settling(); held != own {
		t.Errorf("a host with its own settles with %+v", held)
	}
	if held := (Host{Formulas: own, settle: true}).settling(); held != nil {
		t.Errorf("a settle settles with %+v", held)
	}
}
