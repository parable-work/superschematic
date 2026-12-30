package ruleshandler

// A host with a formula evaluator (#1314), as the TypeScript library's
// test/formulas.test.ts holds one: a Formulas field that gives its source is
// defined only on such a host, which refuses a source its evaluator does; a
// write that leaves a row with a stale formula settles the row's sources in
// its own transaction, so a create, an update and a batch answer with the
// values; a source that fails settles its field with the error; and
// Recalculate computes a type's rows again after a publish. The evaluator is
// a script here, and runtime/formulas/go's own in the last test, in a module
// of the test's, so this one requires no WebAssembly runtime.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// formulasGoFailure is what a source did.
type formulasGoFailure struct{ class, message string }

func (f formulasGoFailure) Error() string                    { return f.message }
func (f formulasGoFailure) FormulaFailure() (string, string) { return f.class, f.message }

// formulasGoScript is an evaluator whose sources are named here. calls are
// the sources it ran, in order, each with its inputs.
type formulasGoScript struct {
	sources map[string]func(inputs map[string]any) (any, error)
	calls   []string
}

func (s *formulasGoScript) Check(source string) error {
	if s.sources[source] == nil {
		return formulasGoFailure{"compile", "no function is named " + source}
	}
	return nil
}

func (s *formulasGoScript) Evaluate(source string, inputs json.RawMessage) (json.RawMessage, error) {
	s.calls = append(s.calls, source+" "+string(inputs))
	var read map[string]any
	if err := json.Unmarshal(inputs, &read); err != nil {
		return nil, err
	}
	value, err := s.sources[source](read)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func formulasGoNumber(inputs map[string]any, name string) float64 {
	value, _ := inputs[name].(float64)
	return value
}

func formulasGoRunner() *formulasGoScript {
	return &formulasGoScript{sources: map[string]func(map[string]any) (any, error){
		"subtotal": func(in map[string]any) (any, error) {
			if formulasGoNumber(in, "quantity") < 0 {
				return nil, formulasGoFailure{"threw", "RangeError: no negative quantity"}
			}
			if formulasGoNumber(in, "quantity") == 0 {
				return nil, nil
			}
			return formulasGoNumber(in, "quantity") * formulasGoNumber(in, "unitPrice"), nil
		},
		"double": func(in map[string]any) (any, error) {
			return formulasGoNumber(in, "quantity") * formulasGoNumber(in, "unitPrice") * 2, nil
		},
		"total": func(in map[string]any) (any, error) {
			return formulasGoNumber(in, "subtotal") * (1 + formulasGoNumber(in, "taxRate")), nil
		},
		"lacking": func(map[string]any) (any, error) { return nil, errors.New("the engine did not start") },
	}}
}

// formulasGoLine is a line whose total reads its subtotal. The config writes
// total first: the core keeps the fields in dependency order, so the host
// computes subtotal before it.
func formulasGoLine(subtotal, total string) string {
	return `{"name":"Line","fields":[
		{"name":"id","typeRef":{"name":"string"},"key":true},
		{"name":"quantity","typeRef":{"name":"number"}},
		{"name":"unitPrice","typeRef":{"name":"number"}},
		{"name":"taxRate","typeRef":{"name":"number"}},
		{"name":"subtotal","typeRef":{"name":"number"}},
		{"name":"total","typeRef":{"name":"number"}}
	],"behaviors":[{"name":"Formulas","config":{"permission":"lines.compute","fields":{
		"total":{"from":["subtotal","taxRate"],` + total + `},
		"subtotal":{"from":["quantity","unitPrice"],` + subtotal + `}
	}}}]}`
}

// formulasGoHost is a store and what its requests are served with.
type formulasGoHost struct {
	t       *testing.T
	store   Store
	options ServeOptions
}

// serve runs a request as alice, who holds no permission of the formulas.
func (h formulasGoHost) serve(request string) Outcome {
	h.t.Helper()
	id, key := fresh()
	outcome, err := Serve(context.Background(), h.store, json.RawMessage(request), Context{Caller: Caller{Subject: "alice"}, Now: 1_000_000, Request: id, ID: key}, h.options)
	if err != nil {
		h.t.Fatalf("%s: %v", request, err)
	}
	return outcome
}

// row is a request's answer.
func (h formulasGoHost) row(request string) map[string]any {
	h.t.Helper()
	outcome := h.serve(request)
	if !outcome.OK() {
		h.t.Fatalf("%s: %s", request, text(h.t, outcome.Refused))
	}
	var row map[string]any
	if err := json.Unmarshal(outcome.Response, &row); err != nil {
		h.t.Fatal(err)
	}
	return row
}

func (h formulasGoHost) publish(document string) {
	h.t.Helper()
	h.row(`{"kind":"define","document":` + document + `}`)
	h.row(`{"kind":"publish","type":"Line"}`)
}

func (h formulasGoHost) has(row map[string]any, expected string) {
	h.t.Helper()
	var want map[string]any
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		h.t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got, held := row[name]; text(h.t, got) != text(h.t, want[name]) || !held && want[name] != nil {
			h.t.Errorf("%s is %s, not %s, in %s", name, text(h.t, got), text(h.t, want[name]), text(h.t, row))
		}
	}
}

func formulasGoOpen(t *testing.T, runner FormulaRunner) formulasGoHost {
	t.Helper()
	return formulasGoHost{t, openStore(t, ":memory:"), ServeOptions{Formulas: &FormulaSettling{Evaluator: runner}}}
}

const formulasGoSources = `"source":"subtotal"`

func TestFormulasGoAHostWithNoEvaluatorRefusesASource(t *testing.T) {
	host := formulasGoOpen(t, formulasGoRunner())
	host.options.Formulas = nil
	refused := host.serve(`{"kind":"define","document":` + formulasGoLine(formulasGoSources, `"source":"total"`) + `}`)
	if refused.OK() || refused.Refused.Code != "invalid_schema" || !strings.HasSuffix(refused.Refused.Message, "gives its source, and this host has no evaluator to run one") {
		t.Fatalf("the define came to %s", text(t, refused))
	}
	// A field that names its function is any host's.
	host.publish(formulasGoLine(`"function":"lines.subtotal"`, `"function":"lines.total"`))
}

func TestFormulasGoADefineRefusesASourceTheEvaluatorDoes(t *testing.T) {
	host := formulasGoOpen(t, formulasGoRunner())
	bad := formulasGoLine(`"source":"nothing"`, `"source":"total"`)
	for _, document := range []string{bad, `{"name":"orders","types":{"Line":` + bad + `}}`} {
		refused := host.serve(`{"kind":"define","document":` + document + `}`)
		if refused.OK() || refused.Refused.Code != "invalid_schema" {
			t.Fatalf("the define came to %s", text(t, refused))
		}
	}
	refused := host.serve(`{"kind":"define","document":` + bad + `}`)
	if want := "type Line: behavior Formulas config: fields: subtotal's source is refused: no function is named nothing"; refused.Refused.Message != want {
		t.Fatalf("the refusal reads %q, not %q", refused.Refused.Message, want)
	}
}

func TestFormulasGoAWriteAnswersWithTheRowItsFormulasSettledTo(t *testing.T) {
	runner := formulasGoRunner()
	host := formulasGoOpen(t, runner)
	host.publish(formulasGoLine(formulasGoSources, `"source":"total"`))

	created := host.row(`{"kind":"create","type":"Line","data":{"id":"a","quantity":2,"unitPrice":5,"taxRate":0.5}}`)
	host.has(created, `{"subtotal":10,"total":15,"formulasHasStale":false,"formulasStale":[]}`)
	// What subtotal gave is what total read.
	if want := []string{`subtotal {"quantity":2,"unitPrice":5}`, `total {"taxRate":0.5,"subtotal":10}`}; !slices.Equal(runner.calls, want) {
		t.Fatalf("the evaluator ran %q, not %q", runner.calls, want)
	}
	host.has(host.row(`{"kind":"update","type":"Line","id":"a","patch":{"quantity":4}}`), `{"subtotal":20,"total":30,"formulasHasStale":false}`)
	// A value of none clears the field, and is no input of the next.
	runner.calls = nil
	none := host.row(`{"kind":"update","type":"Line","id":"a","patch":{"quantity":0}}`)
	host.has(none, `{"subtotal":null,"total":0,"formulasHasStale":false}`)
	if want := `total {"taxRate":0.5}`; len(runner.calls) != 2 || runner.calls[1] != want {
		t.Fatalf("the evaluator ran %q, and last not %q", runner.calls, want)
	}
	// The row a request answers with is the row the store holds.
	if got := host.row(`{"kind":"get","type":"Line","id":"a"}`); text(t, got) != text(t, none) {
		t.Fatalf("a get reads %s, and the update answered %s", text(t, got), text(t, none))
	}
	// Who writes a row may settle none.
	if refused := host.serve(`{"kind":"operation","type":"Line","id":"a","use":"Formulas","operation":"pending","params":{}}`); refused.OK() || refused.Refused.Code != "forbidden" {
		t.Fatalf("alice's pending came to %s", text(t, refused))
	}
}

func TestFormulasGoTheResponseWrittenIsTheSettledRows(t *testing.T) {
	host := formulasGoOpen(t, formulasGoRunner())
	host.publish(formulasGoLine(formulasGoSources, `"source":"total"`))
	host.options.Respond = &Respond{Answer: map[string]string{"kind": "data"}, RequestID: "q1"}
	created := host.serve(`{"kind":"create","type":"Line","data":{"id":"a","quantity":3,"unitPrice":2}}`)
	if created.HTTP == nil || created.HTTP.Status != 200 || !strings.Contains(created.HTTP.Body, `"subtotal":6`) {
		t.Fatalf("the create is written as %s", text(t, created.HTTP))
	}
	batch := host.serve(`{"kind":"batch","items":[{"kind":"update","type":"Line","id":"a","patch":{"quantity":4}}]}`)
	if batch.HTTP == nil || batch.HTTP.Status != 200 || !strings.Contains(batch.HTTP.Body, `"subtotal":8`) {
		t.Fatalf("the batch is written as %s", text(t, batch.HTTP))
	}
}

func TestFormulasGoABatchSettlesOnceAfterItsLastItem(t *testing.T) {
	runner := formulasGoRunner()
	host := formulasGoOpen(t, runner)
	host.publish(formulasGoLine(formulasGoSources, `"source":"total"`))
	answered := host.row(`{"kind":"batch","items":[
		{"kind":"create","type":"Line","data":{"id":"a","quantity":1,"unitPrice":10}},
		{"kind":"create","type":"Line","data":{"id":"b","quantity":2,"unitPrice":10}},
		{"kind":"update","type":"Line","id":"a","patch":{"quantity":3}}
	]}`)
	results := answered["results"].([]any)
	for at, want := range []string{`{"id":"a","subtotal":30,"total":30,"formulasHasStale":false}`, `{"id":"b","subtotal":20,"total":20}`, `{"id":"a","subtotal":30,"total":30}`} {
		host.has(results[at].(map[string]any), want)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("the evaluator ran %q: not two sources for each of two rows", runner.calls)
	}
	// An item refused takes back what the ones before it wrote, and settles
	// nothing.
	runner.calls = nil
	refused := host.serve(`{"kind":"batch","items":[
		{"kind":"update","type":"Line","id":"b","patch":{"quantity":9}},
		{"kind":"create","type":"Line","data":{"id":"a"}}
	]}`)
	if refused.OK() || refused.Refused.Code != "conflict" || len(runner.calls) != 0 {
		t.Fatalf("the batch came to %s, and ran %q", text(t, refused), runner.calls)
	}
	host.has(host.row(`{"kind":"get","type":"Line","id":"b"}`), `{"quantity":2,"subtotal":20}`)
}

func TestFormulasGoASourceThatFailsSettlesAsItsFieldsError(t *testing.T) {
	host := formulasGoOpen(t, formulasGoRunner())
	host.publish(formulasGoLine(formulasGoSources, `"source":"total"`))
	created := host.row(`{"kind":"create","type":"Line","data":{"id":"a","quantity":-1,"unitPrice":5}}`)
	host.has(created, `{"subtotal":null,"total":null,"formulasHasStale":false,"formulasHasError":true}`)
	errs := created["formulasErrors"].(map[string]any)
	if got := text(t, errs["subtotal"]); got != `{"class":"threw","message":"RangeError: no negative quantity"}` {
		t.Fatalf("subtotal's error is %s", got)
	}
	// What reads a failed field fails with it.
	if got := errs["total"].(map[string]any); got["class"] != "input" || got["input"] != "subtotal" {
		t.Fatalf("total's error is %s", text(t, got))
	}
	host.has(host.row(`{"kind":"update","type":"Line","id":"a","patch":{"quantity":3}}`), `{"subtotal":15,"total":15,"formulasHasError":false,"formulasErrors":{}}`)
}

func TestFormulasGoWhatAnEvaluatorCannotRunStaysStale(t *testing.T) {
	host := formulasGoOpen(t, formulasGoRunner())
	host.publish(formulasGoLine(`"source":"lacking"`, `"source":"total"`))
	host.row(`{"kind":"create","type":"Line","data":{"id":"a","quantity":1,"unitPrice":5}}`)
	host.has(host.row(`{"kind":"get","type":"Line","id":"a"}`), `{"quantity":1,"subtotal":null,"formulasStale":["subtotal","total"],"formulasErrors":{}}`)
	// A field that names its function is the host's own code's, and so is
	// what awaits it.
	host.publish(formulasGoLine(`"function":"lines.subtotal"`, `"source":"total"`))
	host.row(`{"kind":"create","type":"Line","data":{"id":"b","quantity":1,"unitPrice":5}}`)
	host.has(host.row(`{"kind":"get","type":"Line","id":"b"}`), `{"subtotal":null,"formulasStale":["subtotal","total"]}`)
}

// formulasGoMoving is a store the fence of whose settle does not hold the
// first time.
type formulasGoMoving struct {
	*SqliteStore
	settles int
}

func (m *formulasGoMoving) Apply(ctx context.Context, unit Unit) (bool, error) {
	if len(unit.Writes) > 0 && unit.Writes[0].Write == "update" {
		if m.settles++; m.settles == 1 {
			return false, nil
		}
	}
	return m.SqliteStore.Apply(ctx, unit)
}

func TestFormulasGoASettleWhoseFenceMovedRunsTheRequestAgain(t *testing.T) {
	runner := formulasGoRunner()
	host := formulasGoOpen(t, runner)
	host.publish(formulasGoLine(formulasGoSources, `"source":"total"`))
	store := &formulasGoMoving{SqliteStore: host.store.(*SqliteStore)}
	host.store = store
	host.has(host.row(`{"kind":"create","type":"Line","data":{"id":"a","quantity":2,"unitPrice":5}}`), `{"subtotal":10,"total":10,"_version":2}`)
	if store.settles != 2 || len(runner.calls) != 4 {
		t.Fatalf("%d settles, and the evaluator ran %q", store.settles, runner.calls)
	}
}

func TestFormulasGoRecalculateComputesATypesRowsAgain(t *testing.T) {
	host := formulasGoOpen(t, formulasGoRunner())
	host.publish(formulasGoLine(formulasGoSources, `"source":"total"`))
	// More rows than a page of staleFormulas holds.
	rows := recalculatePage + 5
	for n := range rows {
		host.row(fmt.Sprintf(`{"kind":"create","type":"Line","data":{"id":"r%03d","quantity":%d,"unitPrice":10}}`, n, n+1))
	}
	again := func(typeName string, options ServeOptions) (Recalculated, error) {
		return Recalculate(context.Background(), host.store, typeName, 1_000_001, fresh, options)
	}
	if done, err := again("Line", host.options); err != nil || done != (Recalculated{}) {
		t.Fatalf("rows none of which is stale: %+v, %v", done, err)
	}
	host.publish(formulasGoLine(`"source":"double"`, `"source":"total"`))
	host.has(host.row(`{"kind":"get","type":"Line","id":"r001"}`), `{"subtotal":20,"formulasStale":["subtotal","total"]}`)
	if done, err := again("Line", host.options); err != nil || done != (Recalculated{Rows: rows, Settled: 2 * rows}) {
		t.Fatalf("the recalculation came to %+v, %v", done, err)
	}
	for _, id := range []string{"r000", "r104"} {
		row := host.row(`{"kind":"get","type":"Line","id":"` + id + `"}`)
		if want := formulasGoNumber(row, "quantity") * 20; formulasGoNumber(row, "subtotal") != want || formulasGoNumber(row, "total") != want {
			t.Fatalf("%s holds %s", id, text(t, row))
		}
	}
	// Nothing with no evaluator, and for a type that composes no Formulas.
	host.row(`{"kind":"define","document":{"name":"Note","fields":[{"name":"title","typeRef":{"name":"string"}}]}}`)
	host.row(`{"kind":"publish","type":"Note"}`)
	for typeName, options := range map[string]ServeOptions{"Line": {}, "Note": host.options} {
		if done, err := again(typeName, options); err != nil || done != (Recalculated{}) {
			t.Fatalf("%s: %+v, %v", typeName, done, err)
		}
	}
	var refused *RefusalError
	if _, err := again("Missing", host.options); !errors.As(err, &refused) || refused.Refusal.Code != "not_found" {
		t.Fatalf("a type the store does not hold: %v", err)
	}
}

func TestFormulasGoTheRunnerSettlesWhatAChangeLeavesStale(t *testing.T) {
	runner := formulasGoRunner()
	runner.sources["sum"] = func(in map[string]any) (any, error) { return formulasGoNumber(in, "amounts"), nil }
	host := formulasGoOpen(t, runner)
	for _, document := range []string{
		`{"name":"Order","fields":[{"name":"id","typeRef":{"name":"string"},"key":true},{"name":"total","typeRef":{"name":"number"}}],"behaviors":[{"name":"Formulas","config":{"permission":"orders.compute","sets":{"amounts":{"schema":"Item","link":"order","fold":"sum","field":"amount"}},"fields":{"total":{"from":["amounts"],"source":"sum"}}}}]}`,
		`{"name":"Item","fields":[{"name":"id","typeRef":{"name":"string"},"key":true},{"name":"order","typeRef":{"name":"Order"},"relation":{"type":"Order"}},{"name":"amount","typeRef":{"name":"number"}}]}`,
	} {
		host.row(`{"kind":"define","document":` + document + `}`)
	}
	host.row(`{"kind":"publish","type":"Order"}`)
	host.row(`{"kind":"publish","type":"Item"}`)
	host.row(`{"kind":"create","type":"Order","data":{"id":"o"}}`)
	host.row(`{"kind":"create","type":"Item","data":{"id":"i","orderId":"o","amount":7}}`)
	ran, err := RunDue(context.Background(), host.store, 1_000_000, SystemCaller(), fresh, host.options)
	if err != nil || len(ran) == 0 {
		t.Fatalf("the runner ran %d changes: %v", len(ran), err)
	}
	host.has(host.row(`{"kind":"get","type":"Order","id":"o"}`), `{"total":7,"formulasHasStale":false}`)
}

// The evaluator of runtime/formulas/go is one the host takes, in a program
// that requires both modules.
func TestFormulasGoTheHostTakesTheEvaluator(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go on PATH")
	}
	dir := t.TempDir()
	modules := map[string]string{
		"github.com/parable-work/superschematic/runtime/rules-handler/go": filepath.Join(checkout, "runtime", "rules-handler", "go"),
		"github.com/parable-work/superschematic/runtime/formulas/go":      filepath.Join(checkout, "runtime", "formulas", "go"),
	}
	mod := "module formulasgohost\n\ngo 1.27.3\n"
	var sums strings.Builder
	for _, path := range slices.Sorted(maps.Keys(modules)) {
		mod += fmt.Sprintf("\nrequire %s v0.0.0\n\nreplace %s => %s\n", path, path, modules[path])
		held, err := os.ReadFile(filepath.Join(modules[path], "go.sum"))
		if err != nil {
			t.Fatal(err)
		}
		sums.Write(held)
	}
	source := `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	formulas "github.com/parable-work/superschematic/runtime/formulas/go"
	ruleshandler "github.com/parable-work/superschematic/runtime/rules-handler/go"
)

func main() {
	evaluator, err := formulas.New()
	if err != nil {
		panic(err)
	}
	layout, err := ruleshandler.LayoutOf("")
	if err != nil {
		panic(err)
	}
	store, err := ruleshandler.OpenSqlite(context.Background(), ":memory:", layout)
	if err != nil {
		panic(err)
	}
	options := ruleshandler.ServeOptions{Formulas: &ruleshandler.FormulaSettling{Evaluator: evaluator}}
	for n, request := range os.Args[1:] {
		outcome, err := ruleshandler.Serve(context.Background(), store, json.RawMessage(request), ruleshandler.Context{
			Caller: ruleshandler.Caller{Subject: "alice"}, Now: 1, Request: fmt.Sprint(n), ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", n),
		}, options)
		if err != nil {
			panic(err)
		}
		if !outcome.OK() {
			fmt.Println(outcome.Refused.Message)
			continue
		}
		fmt.Println(string(outcome.Response))
	}
}
`
	for name, content := range map[string]string{"go.mod": mod, "go.sum": sums.String(), "main.go": source} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	define := func(subtotal string) string {
		return `{"kind":"define","document":` + formulasGoLine(`"source":"`+subtotal+`"`, `"source":"({ subtotal, taxRate }) => subtotal * (1 + (taxRate ?? 0))"`) + `}`
	}
	run := exec.Command("go", "run", "-mod=mod", ".",
		define("({ quantity }: { quantity: number }) => quantity"),
		define("({ quantity, unitPrice }) => { if (quantity < 0) throw new RangeError('no negative quantity'); return quantity * unitPrice; }"),
		`{"kind":"publish","type":"Line"}`,
		`{"kind":"create","type":"Line","data":{"id":"a","quantity":2,"unitPrice":5,"taxRate":0.5}}`,
		`{"kind":"update","type":"Line","id":"a","patch":{"quantity":-1}}`)
	run.Dir = dir
	run.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	// go run writes the modules it downloads to stderr.
	var stderr strings.Builder
	run.Stderr = &stderr
	out, err := run.Output()
	if err != nil {
		t.Fatalf("the program: %v\n%s%s", err, out, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 5 {
		t.Fatalf("the program wrote %s", out)
	}
	if !strings.Contains(lines[0], "subtotal's source is refused: SyntaxError: ") || !strings.Contains(lines[0], "this host runs JavaScript") {
		t.Errorf("a TypeScript source came to %s", lines[0])
	}
	if !strings.Contains(lines[3], `"subtotal":10`) || !strings.Contains(lines[3], `"total":15`) {
		t.Errorf("the create answered %s", lines[3])
	}
	if !strings.Contains(lines[4], `{"class":"threw","message":"RangeError: no negative quantity"}`) {
		t.Errorf("the update answered %s", lines[4])
	}
}
