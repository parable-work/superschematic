# The formula evaluator (TypeScript)

`@superschematic/formulas` runs the source of a `Formulas` field (#1314):
one JavaScript or TypeScript function of an object of its inputs.

```json
{ "name": "Formulas", "config": { "permission": "orders.compute", "fields": {
  "subtotal": { "from": ["quantity", "unitPrice"], "source": "({ quantity, unitPrice }) => quantity * unitPrice" }
} } }
```

The behaviors' core runs no function. It holds a formula field stale while
the hash of its source and inputs differs from the one it was settled
under, lists a row's stale fields with their inputs (`pending`), and takes
the values back (`settle`). A host with this evaluator computes them.

```ts
import { openFormulaEvaluator } from '@superschematic/formulas/node';

const evaluator = await openFormulaEvaluator();
evaluator.check('({ quantity, unitPrice }) => quantity * unitPrice'); // undefined: it compiles, and it is a function
evaluator.evaluate('({ quantity, unitPrice }) => quantity * unitPrice', { quantity: 3, unitPrice: 2.5 });
// { ok: true, value: 7.5 }
evaluator.evaluate('() => Date.now()', {});
// { ok: false, error: { class: 'threw', message: 'ReferenceError: Date is not defined' } }
```

`@superschematic/rules-handler` takes the evaluator as its `formulas`
option, and then settles a row's source formulas in the transaction of the
write that made them stale. So do the HTTP runtime's repositories
(`createOrm(pool, { formulas })`), which a generated TypeScript server
opens with an evaluator when its database has such a field.

## What a source may do

A source runs in QuickJS built to WebAssembly, with nothing of the host's:

| What | In a source |
|------|-------------|
| The clock | `Date` and `performance` are not defined |
| Randomness | `Math.random` is not defined |
| The network, files, the process | `fetch`, `require`, `process` and timers are not defined |
| Code built from text | `eval` is not defined, and `Function` throws |
| State kept between calls | Each call starts from the engine as it was once it had started. The global object and every built-in are frozen |
| Time | A call takes at most `budget` steps (200,000,000, a second at the most). A turn of a loop, a function entered and 32 bytes copied at once each take one, in the engine's own code too. It is a count and no clock, so a source stops at the same place on every host |
| Memory | A call's heap is at most `memoryLimitBytes` (32 MiB, and 64 MiB at the most) |
| Depth | A function that calls itself without end throws a `RangeError`, at the same depth on every host |
| Its value | JSON of at most `maxResultBytes` (1 MiB), nested at most 100 deep; `undefined` and `null` are no value; `NaN`, an infinity, a function, a symbol, a bigint, a promise and a text with U+0000 or half of a surrogate pair are failures |

A call never throws for what a source does. It answers
`{ ok: false, error: { class, message } }`, with the class `compile`,
`threw`, `timeout`, `memory` or `result`, which is what `settle` takes as
the field's error. The next call runs whatever stopped this one.

## The engine

`engine/quickjs.wasm` is the module `quickjs-wasi` 3.6.2 ships with
counters added: steps, the depth of calls, and a bound on its memory. The
Rust hosts (`runtime/engine/rust/formulas`) and the Go hosts
(`runtime/formulas/go`) run the same file, so one source and one set of
inputs give one value on every host, to the bit. The three evaluators run
the cases of `runtime/engine/testdata/formulas/sources.json`.

A tool of the Rust crate makes the file. After a change of it, of the
prelude or of `quickjs-wasi`'s version, from the root of the repository:

```sh
make formulas-engine
```

`make formulas-engine-check` says whether the file is what the tool makes.
`engine/LICENSE` holds the licenses of what the engine is built from.

## TypeScript

A source is JavaScript unless the evaluator is given `stripTypes`, a
function that takes type syntax out of a source. The HTTP runtime's
`stripTypeScriptTypes` is one. Types are taken out and not checked: a
value the field's type refuses is found when it is settled, as an error of
class `invalid`.

## Workers

A Worker has no disk and compiles no WebAssembly from bytes. The
`./workerd` entry imports the engine as a module of the Worker's own:

```ts
import { openFormulaEvaluator } from '@superschematic/formulas/workerd';

const evaluator = await openFormulaEvaluator();
```

Bundle with `*.wasm` external and carry
`dist/superschematic_formulas_quickjs.wasm`, a copy of the engine the
build makes, beside the bundle's main module. A generated server's
`bundle.ts` does both. Make one evaluator for the isolate and keep it.
Each one holds an engine and its memory.

The main entry imports nothing. A host with a bundler of its own can take
`@superschematic/formulas/engine.wasm` through it and give the module to
`createFormulaEvaluator`.
