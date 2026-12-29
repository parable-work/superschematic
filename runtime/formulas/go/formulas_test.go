package formulas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tetratelabs/wazero"
)

// formulasGoCase is one case of the fixture the Rust and the TypeScript
// evaluators run too.
type formulasGoCase struct {
	Name   string          `json:"name"`
	Source string          `json:"source"`
	Inputs json.RawMessage `json:"inputs"`
	Value  json.RawMessage `json:"value"`
	Limits struct {
		Steps            int64 `json:"steps"`
		MemoryLimitBytes int   `json:"memoryLimitBytes"`
		MaxResultBytes   int   `json:"maxResultBytes"`
	} `json:"limits"`
	Error *struct {
		Class   string `json:"class"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c formulasGoCase) options() Options {
	return Options{Steps: c.Limits.Steps, MemoryLimitBytes: c.Limits.MemoryLimitBytes, MaxResultBytes: c.Limits.MaxResultBytes}
}

func formulasGoCases(t *testing.T) []formulasGoCase {
	t.Helper()
	raw, err := os.ReadFile("../../engine/testdata/formulas/sources.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []formulasGoCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) <= 80 {
		t.Fatalf("%d cases", len(fixture.Cases))
	}
	return fixture.Cases
}

// The two ways wazero runs the engine: its compiler where the platform has
// it, as started picks, and its interpreter, which every other platform
// takes.
var formulasGoInterpreted = sync.OnceValues(func() (*engine, error) {
	return startEngine(wazero.NewRuntimeConfigInterpreter(), true)
})

func formulasGoEngines() map[string]func() (*engine, error) {
	return map[string]func() (*engine, error){"platform": started, "interpreter": formulasGoInterpreted}
}

func formulasGoEvaluator(t testing.TB, options Options) *Evaluator {
	t.Helper()
	evaluator, err := With(options)
	if err != nil {
		t.Fatal(err)
	}
	return evaluator
}

// formulasGoValue reads a JSON text to what two hosts' values are held equal
// by: a number to its bits, and an object's members in the order they are
// written.
func formulasGoValue(t testing.TB, text []byte) string {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(text))
	var b strings.Builder
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		if number, ok := token.(float64); ok {
			fmt.Fprintf(&b, "number %x;", math.Float64bits(number))
			continue
		}
		fmt.Fprintf(&b, "%T %v;", token, token)
	}
	if b.Len() == 0 {
		t.Fatalf("%q is no JSON", text)
	}
	return b.String()
}

func TestFormulasGoTheSharedSourcesComeToWhatTheOtherEvaluatorsGive(t *testing.T) {
	for name, engine := range formulasGoEngines() {
		t.Run(name, func(t *testing.T) {
			for _, c := range formulasGoCases(t) {
				evaluator, err := Deferred(c.options())
				if err != nil {
					t.Fatal(err)
				}
				evaluator.engine = engine
				value, err := evaluator.Evaluate(c.Source, c.Inputs)
				var failure *Failure
				switch {
				case c.Error != nil:
					if !errors.As(err, &failure) || string(failure.Class) != c.Error.Class || failure.Message != c.Error.Message {
						t.Errorf("%s: gave %s, %v; want %+v", c.Name, value, err, *c.Error)
					}
				case err != nil:
					t.Errorf("%s: %v", c.Name, err)
				case formulasGoValue(t, value) != formulasGoValue(t, c.Value):
					t.Errorf("%s: gave %s; want %s", c.Name, value, c.Value)
				}
				// A check refuses what does not compile and nothing else.
				compiles := (c.Error == nil || c.Error.Class != "compile") && !strings.HasPrefix(c.Source, "(() => { for")
				if err := evaluator.Check(c.Source); (err == nil) != compiles {
					t.Errorf("%s: the check says %v", c.Name, err)
				}
			}
		})
	}
}

// formulasGoAsk runs one call as engine.ask does, and gives the steps it
// left too.
func formulasGoAsk(t *testing.T, e *engine, c call, options Options) (asked, int64) {
	t.Helper()
	ctx := context.Background()
	in, err := e.running(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer in.close(ctx)
	a, err := in.answer(ctx, e.prelude, c, options)
	if err != nil {
		if a, err = in.stopped(err, options); err != nil {
			t.Fatal(err)
		}
	}
	return a, int64(in.steps.Get()) - 1
}

// The engine polls this host alone (provideImports), so a poll must cost a
// source nothing: with its polls and without them, each source leaves the
// same steps, and stops at the same one.
func TestFormulasGoAPollTakesNoStep(t *testing.T) {
	polling, err := started()
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := startEngine(wazero.NewRuntimeConfig(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = quiet.runtime.Close(context.Background()) }()
	limits := Options{Steps: 10_000_000, MemoryLimitBytes: DefaultMemoryLimitBytes, MaxResultBytes: DefaultMaxResultBytes}
	sources := []formulasGoCase{
		{Name: "a loop", Source: "() => { let n = 0; for (let i = 0; i < 3e5; i++) n += i; return n; }"},
		{Name: "a match that goes back", Source: "() => /(a+)+b/.test('a'.repeat(18))"},
		{Name: "a sort", Source: "() => Array.from({ length: 20000 }, (_, i) => (i * 7919) % 20011).sort((a, b) => a - b)[7]"},
	}
	for _, c := range append(sources, formulasGoCases(t)...) {
		if len(c.Inputs) == 0 {
			c.Inputs = json.RawMessage("{}")
		}
		asked := call{source: c.Source, inputs: c.Inputs}
		a, left := formulasGoAsk(t, polling, asked, limits)
		b, wanted := formulasGoAsk(t, quiet, asked, limits)
		if a.gave != b.gave || (a.failure == nil) != (b.failure == nil) || a.failure != nil && *a.failure != *b.failure {
			t.Errorf("%s: %+v with polls and %+v without", c.Name, a, b)
		}
		if a.failure != nil && a.failure.Class == Timeout {
			continue
		}
		if left != wanted {
			t.Errorf("%s: %d steps left with polls and %d without", c.Name, left, wanted)
		}
	}
	// To the step: what a source takes is enough, and one less is not.
	for _, c := range sources {
		asked := call{source: c.Source, inputs: []byte("{}")}
		_, left := formulasGoAsk(t, quiet, asked, limits)
		for name, e := range map[string]*engine{"polling": polling, "quiet": quiet} {
			exact := limits
			exact.Steps -= left
			if a, left := formulasGoAsk(t, e, asked, exact); a.failure != nil || left != 0 {
				t.Errorf("%s, %s: %d steps are its count, and it gave %+v with %d left", c.Name, name, exact.Steps, a, left)
			}
			exact.Steps--
			if a, _ := formulasGoAsk(t, e, asked, exact); a.failure == nil || a.failure.Class != Timeout {
				t.Errorf("%s, %s: a step less than its count gave %+v", c.Name, name, a)
			}
		}
	}
}

// Go cannot stop a goroutine in compiled WebAssembly, so a source that runs
// to the end of its steps would hold a collection of the heap, and every
// other goroutine with it, until it ended. Several collections end while it
// runs.
func TestFormulasGoARunawaySourceHoldsUpNoCollection(t *testing.T) {
	evaluator := formulasGoEvaluator(t, Options{})
	done := make(chan error)
	go func() {
		_, err := evaluator.Evaluate("() => { for (;;) {} }", json.RawMessage("{}"))
		done <- err
	}()
	for collections := 0; ; collections++ {
		select {
		case err := <-done:
			var failure *Failure
			if !errors.As(err, &failure) || failure.Class != Timeout {
				t.Fatal(err)
			}
			if collections < 10 {
				t.Fatalf("%d collections ended while the source ran", collections)
			}
			return
		default:
			runtime.GC()
		}
	}
}

func TestFormulasGoACallSeesNothingOfAnotherWhateverStoppedIt(t *testing.T) {
	evaluator := formulasGoEvaluator(t, Options{Steps: 2_000_000, MemoryLimitBytes: 8 << 20})
	inputs := json.RawMessage(`{"items":[{"price":1.1,"count":3},{"price":2.2,"count":7}]}`)
	source := "({ items }) => items.map(i => i.price * i.count).reduce((a, b) => a + b, 0)"
	first, err := evaluator.Evaluate(source, inputs)
	if err != nil {
		t.Fatal(err)
	}
	for round := range 200 {
		if round%20 == 0 {
			for _, stopped := range []string{
				"() => { for (;;) {} }",
				"() => { throw 1; }",
				"() => { const kept = []; for (;;) kept.push(new Array(9999).fill(1)); }",
				"() => { const f = () => f(); f(); }",
			} {
				if value, err := evaluator.Evaluate(stopped, json.RawMessage("{}")); err == nil {
					t.Fatalf("%s gave %s", stopped, value)
				}
			}
		}
		if again, err := evaluator.Evaluate(source, inputs); err != nil || string(again) != string(first) {
			t.Fatalf("round %d gave %s, %v; the first gave %s", round, again, err, first)
		}
	}
}

func TestFormulasGoOneEvaluatorServesManyGoroutinesAtOnce(t *testing.T) {
	evaluator := formulasGoEvaluator(t, Options{})
	var group sync.WaitGroup
	for tenant := range 12 {
		group.Go(func() {
			for call := range 20 {
				inputs := json.RawMessage(fmt.Sprintf(`{"a":%d}`, tenant*1000+call))
				if value, err := evaluator.Evaluate("({ a }) => a", inputs); err != nil || string(value) != fmt.Sprint(tenant*1000+call) {
					t.Errorf("%s gave %s, %v", inputs, value, err)
				}
				_, err := evaluator.Evaluate("() => { const f = () => f(); f(); }", inputs)
				var failure *Failure
				if !errors.As(err, &failure) || failure.Class != Threw {
					t.Errorf("a deep call gave %v", err)
				}
			}
		})
	}
	group.Wait()
}

func TestFormulasGoWhatTheHostRefusesIsNoFailureOfTheSource(t *testing.T) {
	evaluator := formulasGoEvaluator(t, Options{})
	for name, inputs := range map[string]string{
		"no JSON":   `{"a":`,
		"nothing":   ``,
		"a list":    `[1]`,
		"a null":    `null`,
		"two texts": `{} {}`,
	} {
		value, err := evaluator.Evaluate("() => 1", json.RawMessage(inputs))
		var failure *Failure
		if err == nil || errors.As(err, &failure) || !strings.HasPrefix(err.Error(), "the formula engine did not run: ") {
			t.Errorf("%s gave %s, %v", name, value, err)
		}
	}
	for _, options := range []Options{
		{MemoryLimitBytes: MaxMemoryLimitBytes + 1}, {Steps: -1}, {MemoryLimitBytes: -1}, {MaxResultBytes: -1},
	} {
		if _, err := With(options); err == nil {
			t.Errorf("%+v is taken", options)
		}
	}
}

func TestFormulasGoLimitsLeftOutAreTheDefaults(t *testing.T) {
	evaluator, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := evaluator.Options(), (Options{DefaultSteps, DefaultMemoryLimitBytes, DefaultMaxResultBytes}); got != want {
		t.Errorf("the limits are %+v, want %+v", got, want)
	}
	most := formulasGoEvaluator(t, Options{Steps: math.MaxInt64, MemoryLimitBytes: MaxMemoryLimitBytes})
	if value, err := most.Evaluate("() => 1", json.RawMessage("{}")); err != nil || string(value) != "1" {
		t.Errorf("the most steps gave %s, %v", value, err)
	}
}

func TestFormulasGoInputsLongerThanTheHeapAreOutOfMemory(t *testing.T) {
	evaluator := formulasGoEvaluator(t, Options{MemoryLimitBytes: 4 << 20})
	inputs := json.RawMessage(`{"text":"` + strings.Repeat("x", 5<<20) + `"}`)
	_, err := evaluator.Evaluate("({ text }) => text.length", inputs)
	var failure *Failure
	if !errors.As(err, &failure) || failure.Class != Memory {
		t.Errorf("gave %v", err)
	}
	if class, message := failure.FormulaFailure(); class != "memory" || message != noMemory || failure.Error() != "memory: "+noMemory {
		t.Errorf("reads as %s, %s", class, message)
	}
}

func TestFormulasGoAFunctionMeetsItsInputsInTheirOrder(t *testing.T) {
	evaluator := formulasGoEvaluator(t, Options{})
	value, err := evaluator.Evaluate("(inputs) => Object.keys(inputs)", json.RawMessage(` { "z": 1, "a": 2, "m": 1.50 } `))
	if err != nil || string(value) != `["z","a","m"]` {
		t.Errorf("gave %s, %v", value, err)
	}
}

func TestFormulasGoEveryHostHoldsTheSameEngineAndItsLicenses(t *testing.T) {
	license, err := os.ReadFile("engine/LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"../../engine/rust/formulas/engine", "../typescript/engine"} {
		for file, held := range map[string][]byte{"quickjs.wasm": engineWasm, "LICENSE": license} {
			other, err := os.ReadFile(dir + "/" + file)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(other, held) {
				t.Errorf("%s/%s differs from engine/%s", dir, file, file)
			}
		}
	}
}

func TestFormulasGoNestingCountsListsAndObjectsAndNoBracketInAText(t *testing.T) {
	for text, deep := range map[string]int{
		"1": 0, "[1]": 1, "[[1],[[2]]]": 3, `{"a":"[[[","b":{"c":"\"[["}}`: 2, `["\\",[1]]`: 2,
	} {
		if got := nesting(text); got != deep {
			t.Errorf("%s is %d deep, want %d", text, got, deep)
		}
	}
}

func TestFormulasGoALongMessageIsCutAtWhatSettleTakes(t *testing.T) {
	message := []rune(failed(Compile, strings.Repeat("\u00e9", 3000)).Message)
	if len(message) != maxMessage || !slices.Equal(message[maxMessage-2:], []rune("\u00e9\u2026")) {
		t.Errorf("the message is %d characters", len(message))
	}
	if whole := strings.Repeat("\u00e9", maxMessage); failed(Threw, whole).Message != whole {
		t.Error("a message of what settle takes is cut")
	}
}

// What a small source and one over two hundred rows take, each alone.
func BenchmarkFormulasGoTiny(b *testing.B) {
	formulasGoBenchmark(b, "({ a }) => a", json.RawMessage(`{"a":1}`))
}

func BenchmarkFormulasGoTwoHundredRows(b *testing.B) {
	rows := make([]string, 200)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"price":%d.25,"count":%d}`, i, i%7)
	}
	formulasGoBenchmark(b, "({ items }) => items.map(i => i.price * i.count).reduce((a, b) => a + b, 0)",
		json.RawMessage(`{"items":[`+strings.Join(rows, ",")+`]}`))
}

func formulasGoBenchmark(b *testing.B, source string, inputs json.RawMessage) {
	for _, name := range []string{"platform", "interpreter"} {
		b.Run(name, func(b *testing.B) {
			evaluator := formulasGoEvaluator(b, Options{})
			evaluator.engine = formulasGoEngines()[name]
			if err := evaluator.Check(source); err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				if _, err := evaluator.Evaluate(source, inputs); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
