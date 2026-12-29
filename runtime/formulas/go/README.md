# The formula evaluator (Go)

`github.com/parable-work/superschematic/runtime/formulas/go` (package
`formulas`) runs the source of a `Formulas` field (#1314): one JavaScript
function of an object of its inputs. It is the Go host's evaluator, as
`@superschematic/formulas` (`runtime/formulas/typescript`) is a TypeScript
host's and `superschematic-formulas` (`runtime/engine/rust/formulas`) a Rust
one's. All three run one engine file, byte for byte, and the cases of
`runtime/engine/testdata/formulas/sources.json`.

```go
evaluator, err := formulas.New()

value, err := evaluator.Evaluate(
	"({ quantity, unitPrice }) => quantity * unitPrice",
	json.RawMessage(`{"quantity":3,"unitPrice":2.5}`)) // 7.5

_, err = evaluator.Evaluate("() => Date.now()", json.RawMessage(`{}`))
// threw: ReferenceError: Date is not defined
```

- `New` and `With(Options)` compile the engine, once a process. `Deferred`
  leaves that to the first call.
- `Check` says whether a source compiles and is one function.
- `Evaluate` gives the value as JSON, `null` for none.
- A `*Failure` is what the source did: its class (`compile`, `threw`,
  `timeout`, `memory` or `result`) and its message, which `settle` takes as
  the field's error. Any other error is what the host lacked. A host
  settles nothing with it.
- One evaluator serves any number of goroutines.

The hosts take it without requiring this module. `runtime/rules/go` settles
with it (`rules.SettleFormulasWith`, `Host.Formulas`), which a generated Go
server, job or worker does when its database has such a field, and
`runtime/rules-handler/go` is development mode's
(`ServeOptions.Formulas`).

## What a source may do

What it may do on every host: `runtime/formulas/typescript/README.md`
states it. The limits are `Options`. A field left at zero takes its default.

| Option | Default | |
|--------|---------|--|
| `Steps` | 200,000,000 | A function entered, a turn of a loop and 32 bytes copied at once each take one |
| `MemoryLimitBytes` | 32 MiB | 64 MiB at the most |
| `MaxResultBytes` | 1 MiB | The value as JSON text |

A source is JavaScript. This host strips no types: a source with
TypeScript's types is a `compile` failure that says so.

## The engine

`engine/quickjs.wasm` runs on [wazero](https://wazero.io), which is Go
alone, so the module needs no cgo and no archive. A tool of the Rust crate
writes the three copies of the file (`make formulas-engine`), and
`make formulas-engine-check` says whether they are what it makes.

wazero compiles the engine to machine code on 64-bit ARM and x86 (with
SSE4.1) under Linux, macOS, Windows and the BSDs it supports. Anywhere else
it interprets it, which gives the same values and stops a source at the
same step, forty to a hundred times slower. On an Apple M3 Max:

| | Compiled | Interpreted | The Rust evaluator |
|--|--|--|--|
| The engine's start, once a process | 0.2 s | 0.4 s | 0.4 s |
| `({ a }) => a` | 22 µs | 1 ms | 51 µs |
| A sum over 200 rows of two numbers | 0.3 ms | 30 ms | 0.25 ms |
| A source that never ends, to its default steps | 0.7 s | 30 s | 0.35 s |

Lower `Steps` on a host that interprets.

### A source and the rest of the process

Go cannot stop a goroutine inside compiled WebAssembly. A collection of
Go's heap stops every goroutine for a moment, so it would wait for a source
to end, and every request with it. The engine therefore polls its host
every ten thousand turns of its interpreter, and in a long match of a
regular expression, and each poll is a place Go can stop it. A source that
never ends holds a collection for about a millisecond this way.

One built-in call that runs long is no turn of the interpreter:
`TypedArray.prototype.sort`, a search of a very long text, or a product of
very large bigints polls nothing until it returns. At the default steps the
longest such call holds a collection for about half a second. A server that
takes its sources from people it does not trust sets `Steps` lower.

A poll takes a step of the count, which the host gives back, so a source
takes the steps it takes on the other hosts.

## Testing

```sh
cd runtime/formulas/go && go test ./...
```

The cases run on wazero's compiler and on its interpreter.
