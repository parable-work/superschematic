package tsreader

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// formulasCheckInputs is an argument with a member of each shape a source
// reads.
var formulasCheckInputs = []FunctionInput{
	{Name: "quantity", Type: "number"},
	{Name: "unitPrice", Type: "number", Optional: true},
	{Name: "tags", Type: "string[]"},
	{Name: "tier", Type: `"gold" | "silver"`, Optional: true},
	{Name: "customer.tier", Type: "string", Optional: true},
	{Name: "lines", Type: "{ amount: number; note?: string }[]"},
	{Name: "json", Type: "any"},
}

// formulasCheckErrors are the errors of each function, as line:column
// message.
func formulasCheckErrors(t *testing.T, functions []Function) [][]string {
	t.Helper()
	found, err := CheckFunctions(functions)
	if err != nil {
		t.Fatalf("CheckFunctions: %v", err)
	}
	if len(found) != len(functions) {
		t.Fatalf("CheckFunctions gave %d results of %d functions", len(found), len(functions))
	}
	out := make([][]string, len(found))
	for i, errs := range found {
		for _, one := range errs {
			out[i] = append(out[i], fmt.Sprintf("%d:%d %s", one.Line, one.Col, one.Msg))
		}
	}
	return out
}

// A source is held to what it is handed and what its field takes, in
// JavaScript as in TypeScript (#1314), and a source that is right is never
// refused for a type it does not write.
func TestFormulasCheckSources(t *testing.T) {
	const noSandbox = " The sandbox a formula runs in does not have it."
	cases := []struct {
		source string
		// want are the errors' place and the start of what they say.
		want []string
	}{
		// Right as JavaScript.
		{source: "({ quantity, unitPrice }) => quantity * (unitPrice ?? 0)"},
		{source: "({ quantity, unitPrice = 2 }) => quantity * unitPrice"},
		{source: "(row) => { if (!row.tier) return; return row.quantity; }"},
		{source: "function (row) { return row.quantity; }"},
		{source: "() => null"},
		{source: "() => {}"},
		{source: "({ json }) => json.foo.bar"},
		{source: "({ lines }) => lines.map((line) => line.amount).reduce((a, b) => a + b, 0)"},
		{source: "({ quantity, ...rest }) => quantity + Object.values(rest).length"},
		{source: "(() => { let calls = 0; return () => ++calls; })()"},
		{source: "(row) => row.quantity // the end"},
		// Right, though one setting of noImplicitAny or the other refuses
		// each.
		{source: "({ lines }) => { const by = {}; for (const line of lines) by[line.note ?? ''] = line.amount; return by.x; }"},
		{source: "({ lines }) => { let best = null; for (const line of lines) if (best === null || line.amount > best) best = line.amount; return best; }"},
		{source: "({ lines }) => { const out = []; for (const line of lines) out.push(line.amount); return out[0]; }"},
		{source: "({ quantity }) => { const add = (a, b) => a + b; return add(quantity, 1); }"},
		// Right as TypeScript.
		{source: "({ quantity }: { quantity: number }): number => quantity"},
		{source: "({ lines }: { lines: { amount: number }[] }): number => { const out = []; for (const line of lines) out.push(line.amount); return out[0]; }"},
		{source: "({ quantity }) => quantity as any"},
		// What the sandbox has and the library does not.
		{source: "({ quantity }) => Math.sumPrecise([quantity, atob(btoa('x')).length])"},
		// A name of its own.
		{source: "() => { const Date = { now: () => 1 }; return Date.now(); }"},

		// Wrong.
		{source: "({ quantity, unitPrice }) => quantity * unitPrice", want: []string{"1:41 'unitPrice' is possibly 'undefined'."}},
		{source: "({ quantity, unitPrice }: { quantity: number; unitPrice: number }) => quantity * unitPrice", want: []string{"1:1 "}},
		{source: "(row) =>\n  row.quantitty", want: []string{"2:7 Property 'quantitty' does not exist on type "}},
		{source: "(row) => row['customer.tier'].length", want: []string{"1:10 Object is possibly 'undefined'."}},
		{source: "({ quantity }) => 'x' + quantity", want: []string{"1:19 Type 'string' is not assignable to type 'number'."}},
		{source: "({ quantity }) => { const x = 'x' + quantity; if (quantity) return 1; return x; }", want: []string{"1:78 Type 'string' is not assignable to type 'number'."}},
		{source: "({ tier }) => tier === 'glod' ? 1 : 2", want: []string{"1:15 This comparison appears to be unintentional"}},
		{source: "({ tags }) => tags.reduce((a, b) => a + b, '')", want: []string{"1:15 Type 'string' is not assignable to type 'number'."}},
		{source: "({ lines }) => { let best = null; const by = {}; for (const line of lines) { by.x = 1; if (best === null || line.amount > best) best = line.amount; } return (best ?? 0) + by.x + lines.nope; }", want: []string{"1:185 Property 'nope' does not exist on type "}},
		{source: "async () => 1", want: []string{"1:13 Type 'Promise<number>' is not assignable to type 'number'."}},
		{source: "(row, extra) => row.quantity + extra", want: []string{"1:1 "}},
		{source: "() => () => 1", want: []string{"1:7 "}},
		{source: "({})", want: []string{"1:1 Type '{}' is no function: a source is one function of its inputs."}},
		{source: "({ quantity }: { quantity: string }): number => quantity.length", want: []string{"1:1 "}},
		{source: "({ quantity }: { quantity: number }): string => 'x' + quantity", want: []string{"1:39 Type 'string' is not assignable to type 'number'."}},
		{source: "({ quantity }: { quantity: number }): string => { return quantity; }", want: []string{"1:39 Type 'string' is not assignable to type 'number'.", "1:51 Type 'number' is not assignable to type 'string'."}},

		// What the sandbox lacks.
		{source: "() => Date.now()", want: []string{"1:7 Cannot find name 'Date'." + noSandbox}},
		{source: "() => globalThis.Date.now()", want: []string{"1:18 Cannot find name 'Date'." + noSandbox}},
		{source: "() => Math.random()", want: []string{"1:12 Property 'random' does not exist on type 'Math'." + noSandbox}},
		{source: "() => new Intl.NumberFormat('en').format(1).length", want: []string{"1:11 Cannot find name 'Intl'." + noSandbox}},
		{source: "() => eval('1')", want: []string{"1:7 Cannot find name 'eval'." + noSandbox}},
		{source: "() => new Function('return 1')()", want: []string{"1:11 Cannot find name 'Function'." + noSandbox}},
		{source: "() => fetch('x')", want: []string{"1:7 Cannot find name 'fetch'."}},
		{source: "() => process.env.HOME", want: []string{"1:7 Cannot find name 'process'."}},
		{source: "() => { console.log(1); return 1; }", want: []string{"1:9 Cannot find name 'console'."}},
		{source: "() => setTimeout(() => 1, 1)", want: []string{"1:7 Cannot find name 'setTimeout'."}},
	}
	functions := make([]Function, len(cases))
	for i, one := range cases {
		functions[i] = Function{ID: one.source, Source: one.source, Inputs: formulasCheckInputs, Answer: "number"}
	}
	for i, got := range formulasCheckErrors(t, functions) {
		if !slices.EqualFunc(got, cases[i].want, strings.HasPrefix) {
			t.Errorf("%s\n got %q\nwant %q", cases[i].source, got, cases[i].want)
		}
	}
}

// A source that does not parse has its first syntax error alone, whatever
// types are wrong beside it.
func TestFormulasCheckSyntax(t *testing.T) {
	for source, place := range map[string]string{
		"({ a }) => a *":               "1:15 ",
		"({ quantity }) => quantity }": "1:28 ",
		"({ quantity }) =>\n  if":      "2:3 ",
		"":                             "1:1 ",
	} {
		got := formulasCheckErrors(t, []Function{{ID: "one", Source: source, Inputs: formulasCheckInputs, Answer: "number"}})[0]
		if len(got) != 1 || !strings.HasPrefix(got[0], place) {
			t.Errorf("%q: got %q, want one error at %s", source, got, place)
		}
	}
}

// A member another function gives is missing only when that function may
// answer no value, which its own text says.
func TestFormulasCheckChains(t *testing.T) {
	of := func(name string) []FunctionInput {
		return []FunctionInput{{Name: name, Type: "number", By: name}}
	}
	const sizes = `"big" | "small"`
	functions := []Function{
		{ID: "a", Source: "({ q }) => q * 2", Inputs: []FunctionInput{{Name: "q", Type: "number"}}, Answer: "number"},
		{ID: "b", Source: "({ a }) => a > 2 ? a : null", Inputs: of("a"), Answer: "number"},
		{ID: "c", Source: "({ b }) => b * 2", Inputs: of("b"), Answer: "number"},
		{ID: "d", Source: "({ a }: { a: number }): number => a * 2", Inputs: of("a"), Answer: "number"},
		{ID: "e", Source: "({ d }) => { if (d > 2) return 'big'; return 'small'; }", Inputs: of("d"), Answer: sizes},
		{ID: "f", Source: "({ d }) => { if (d > 2) return 'bg'; return 'small'; }", Inputs: of("d"), Answer: sizes},
	}
	want := [][]string{nil, nil, {"1:12 'b' is possibly 'undefined'."}, nil, nil, {`1:32 Type '"bg"' is not assignable to type '"big" | "small"'.`}}
	for i, got := range formulasCheckErrors(t, functions) {
		if !slices.Equal(got, want[i]) {
			t.Errorf("%s\n got %q\nwant %q", functions[i].Source, got, want[i])
		}
	}
}

// The corpus of sources the evaluators are held to
// (runtime/engine/testdata/formulas): one that gives a value is not refused
// here, and one that is no function, or that names what the sandbox does
// not have, is.
func TestFormulasCheckCorpus(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("..", "..", "..", "runtime", "engine", "testdata", "formulas", "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Cases []struct {
			Name   string                     `json:"name"`
			Source string                     `json:"source"`
			Inputs map[string]json.RawMessage `json:"inputs"`
			Error  *struct {
				Class   string `json:"class"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(text, &corpus); err != nil {
		t.Fatal(err)
	}
	functions := make([]Function, len(corpus.Cases))
	for i, one := range corpus.Cases {
		// One of the sources reads an a the case gives none of.
		inputs := []FunctionInput{{Name: "a", Type: "any", Optional: true}}
		for _, name := range slices.Sorted(maps.Keys(one.Inputs)) {
			if name != "a" {
				inputs = append(inputs, FunctionInput{Name: name, Type: "any"})
			}
		}
		functions[i] = Function{ID: one.Name, Source: one.Source, Inputs: inputs, Answer: "any"}
	}
	// Two hold values of two types where TypeScript takes one of a variable
	// or a list, and run all the same: a JSDoc type says so in a source.
	mixed := []string{"a stable sort", "a value of 100 levels"}
	valued, refused := 0, 0
	for i, got := range formulasCheckErrors(t, functions) {
		one := corpus.Cases[i]
		switch {
		case one.Error == nil:
			valued++
			if (len(got) > 0) != slices.Contains(mixed, one.Name) {
				t.Errorf("%s: %s gives a value, and the check says %q", one.Name, one.Source, got)
			}
		case strings.HasSuffix(one.Error.Message, " is not defined"),
			strings.HasSuffix(one.Error.Message, "a formula's source is one function of its inputs"),
			one.Name == "randomness", one.Name == "a source that ends early":
			refused++
			if len(got) == 0 {
				t.Errorf("%s: %s fails with %s, and is not refused", one.Name, one.Source, one.Error.Message)
			}
		}
	}
	if valued < 20 || refused < 10 {
		t.Errorf("the corpus holds %d sources that give a value and %d the check refuses: it is read wrong", valued, refused)
	}
}
