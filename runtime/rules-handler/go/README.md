# Development mode's handler (Go)

`github.com/parable-work/superschematic/runtime/rules-handler/go` (package
`ruleshandler`) is development mode's request handler (D117, #590; D103's
step 6, #587) for a server written by hand in Go. It links
`superschematic-rules-handler-wasm`'s native build, its static archive, and
drives it over the same JSON C ABI that `@superschematic/rules-handler`
(`runtime/rules-handler/typescript`) loads as WebAssembly. The guide is
`docs/src/content/docs/guides/development-mode.md`.

```go
layout, _ := ruleshandler.LayoutOf("")
store, _ := ruleshandler.OpenSqlite(ctx, "dev.db", layout)
defer store.Close()

me := ruleshandler.Caller{Subject: "alice"}
outcome, _ := ruleshandler.Serve(ctx, store,
	json.RawMessage(`{"kind":"create","type":"Order","data":{"title":"Desk"}}`),
	ruleshandler.Context{Caller: me, Now: time.Now().UnixMilli(), Request: uuid.NewString(), ID: uuid.NewString()},
	ruleshandler.ServeOptions{})

// The change queue and the deadlines due, as the system.
fresh := func() (string, string) { return uuid.NewString(), uuid.NewString() }
ruleshandler.RunDue(ctx, store, time.Now().UnixMilli(), ruleshandler.SystemCaller(), fresh, ruleshandler.ServeOptions{})
```

- `Call`, `LayoutOf` and `Declare` are the binding: one JSON document
  through the C ABI and one back
  (`runtime/engine/rust/rules-handler-wasm/src/lib.rs` states each
  operation's documents).
- `Serve` and `RunDue` are the host loop over a `Store`, as the Rust
  handler's `serve` and `run_due` and the TypeScript library's are: a
  request's reads answered in its transaction, its unit applied whole, and
  the request run again from fresh state when a fence did not hold, up to
  the layout's `maxAttempts`, then refused as busy.
- `SqliteStore` is the development layout over one `database/sql`
  connection of any SQLite driver; `OpenSqlite` opens one on
  `modernc.org/sqlite`. Its tables are the ones `superschematic-rules-dev`'s
  `SqliteStore` and the TypeScript library's create, so a file any of the
  three hosts wrote, the others read.
- A store's answer carries a column's JSON text into the handler as it is
  (`json.RawMessage`), so a number wider than a double reaches it
  unrounded.

## Formulas that give their source

`ServeOptions.Formulas` gives the host an evaluator of formulas' sources
(#1314), a `FormulaRunner`: `runtime/formulas/go`'s `Evaluator`, which this
module does not require.

```go
evaluator, _ := formulas.New()
options := ruleshandler.ServeOptions{Formulas: &ruleshandler.FormulaSettling{Evaluator: evaluator}}

ruleshandler.Serve(ctx, store, request, rc, options)
// After a publish, which may have changed a source.
ruleshandler.Recalculate(ctx, store, "Line", now, fresh, options)
```

- A define refuses a source the evaluator refuses, with its reason. Without
  an evaluator the host refuses every define and publish of a source.
- A request that leaves a row with a stale formula settles the row in its
  own transaction, as `FormulaSettling.Caller` (`SystemCaller` unless
  given) with the permission the type's config names. A create, an update
  and an upsert answer with the settled row. A batch settles once, after
  its last item.
- A source that fails (an error that is a `FormulaFailure`) settles its
  field with the error. A settle the handler refuses, and an evaluator that
  cannot run, leave the row stale, and the write stands.
- `Recalculate` settles a type's stale rows, each in a transaction of its
  own. `Serve` does not call it.

The evaluator runs JavaScript alone: a define refuses a source with
TypeScript's types.

## What is left

This is the first step. The routes (the TypeScript library's `dev.http`),
the event stream and the tools (`dev.tools`, `dev.callTool`,
`dev.mcpTools`) are a second step; the C ABI already carries their
operations (`route`, `respond`, `events`, `tool`), which `Call` reaches.

## Building and testing

```
scripts/rules-handler-archive.sh   # stages lib/<goos>_<goarch>/libsuperschematic_rules_handler.a
cd runtime/rules-handler/go && go test ./...
```

`scripts/rules-handler-archive.sh` builds the crate's staticlib with the
toolchain `tools.env` names and writes the archive's digest into the
gitignored `archive_stamp_<goos>_<goarch>.go`, so a rebuilt archive relinks
a cached test binary. No prebuilt archive is published yet, so its
`--prebuilt` fails and says so. Outside this checkout, put
`$(scripts/rules-handler-archive.sh --print)` in `CGO_LDFLAGS`.

- `transcript_test.go` replays every transcript rules-dev's replay names
  (`rules-dev/tests/transcript.rs`, with its floors) over SQLite, in memory
  and in a file.
- `session_test.go` runs rules-dev's store session and holds each answer to
  `runtime/engine/testdata/rules-dev/session.json`.
- `crosshost_test.go` builds `superschematic-dev` when cargo is on `PATH`
  (or takes `SUPERSCHEMATIC_DEV_BIN`) and reads SQLite files across the two
  hosts, both ways.
- `host_test.go` holds the binding's error documents, the busy refusal, a
  store's refusal and the runner.
- `formulas_test.go` holds a host with an evaluator: a scripted one, and
  `runtime/formulas/go`'s in a program of the test's own.

The package does not import `runtime/rules/go`. The core's archive and this
one each carry the core and Rust's standard library, so a binary that links
both holds those symbols twice and the linker keeps one copy of each: build
both archives from one checkout with the toolchain `tools.env` names, as
`scripts/lib/archive.sh` does, or a function of one may run the other's
code.
