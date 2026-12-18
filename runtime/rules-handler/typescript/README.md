# Development mode's handler (TypeScript)

`@superschematic/rules-handler` is development mode's request handler
(D117, #590; D103's step 6, #587) for a server written by hand in
TypeScript. It is `superschematic-rules-handler` built for
`wasm32-unknown-unknown` from `runtime/engine/rust/rules-handler-wasm`,
driven over its JSON C ABI with no generated glue, as `@superschematic/rules`
drives the core's. The guide is
`docs/src/content/docs/guides/development-mode.md`, "From TypeScript".

```ts
import { devCallers } from '@superschematic/rules-handler';
import { openDev } from '@superschematic/rules-handler/sqlite';

const dev = await openDev('dev.db', { authenticate: devCallers({ subject: 'developer' }) });
const me = { subject: 'alice', permissions: [] };
await dev.request(me, { kind: 'define', document: order });
await dev.request(me, { kind: 'publish', type: 'Order' });
const row = await dev.request(me, { kind: 'create', type: 'Order', data: { title: 'Desk' } });

Bun.serve({ fetch: request => dev.http(request) });
setInterval(() => dev.runDue(), 1000);
```

- The entry imports nothing, so it runs in Bun, Node, Workers and a
  browser. `@superschematic/rules-handler/sqlite` opens the store on
  `bun:sqlite`, a file or `:memory:`, and runs on Bun alone.
- `SqliteStore` is the development layout over any synchronous SQLite
  connection whose statements bind positional parameters: `bun:sqlite`'s
  `Database`, or `node:sqlite`'s `DatabaseSync`. Its tables are the ones
  `superschematic-rules-dev`'s `SqliteStore` creates, so a file either host
  wrote, the other reads.
- `@superschematic/rules-handler/postgres` keeps the layout in a Postgres
  schema with the tables and statements of `superschematic-rules-dev`'s
  `PgStore`, over `pg` (an optional peer), and each request takes the
  schema's advisory lock under `PgStore`'s key, so either host serves a
  schema the other wrote. `@superschematic/rules-handler/d1` keeps it on
  Cloudflare D1 and imports nothing: a request's reads run first and its
  unit is one batch that re-reads each of them and fails whole when one
  moved, as the behaviors' adapter runs on D1. Both are `AsyncStore`s that
  `AsyncDev` serves.
- `serve` and `runDue` are the host loop over a `Store`, as the Rust
  handler's are. `Dev` is the host: a clock, a runner, a policy, the
  routes (`dev.http`), a typed `dev.request`, the event stream, and the
  tools (`dev.tools`, `dev.callTool`, `dev.mcpTools`). `dev.mcpTools`
  names the tools whose policy asks (`confirms`, D93), whose calls the
  transport confirms with the `McpConfirmations` the host gives it. The
  tools carry the core's invocation policy unless `declare` is given an
  extension's (`handler.declare(files, invocationPolicy)`), as the
  registry of the project's compiler holds it.
- A store's answer carries a column's JSON text into the module as it is,
  so a number wider than a double reaches the handler unrounded. A unit's
  values come back through `JSON.parse`; pass `codec` for a lossless one.

## Formulas that give their source

A Formulas field may give its JavaScript or TypeScript `source` in place
of a function's name (#1314). A host runs one only with an evaluator,
which `@superschematic/formulas` makes:

```ts
import { openFormulaEvaluator } from '@superschematic/formulas/node';
import { openDev } from '@superschematic/rules-handler/sqlite';

const dev = await openDev('dev.db', { formulas: await openFormulaEvaluator() });
```

A define then checks each source, a write that leaves a row stale settles
the row's sources in its own transaction (a second batch on D1), as the
host's runner holding the permission the config names, and a publish
computes the type's rows again; `recalculate: 'whenAsked'` leaves that to
`dev.recalculate(type)`. Without `formulas` the host refuses a define of
such a field.

## Building and testing

```
bun install
bun run build   # tsc, then scripts/build-wasm.mjs
bun run test    # build, typecheck the tests, bun test test, node test/node.mjs
```

`scripts/build-wasm.mjs` builds `superschematic-rules-handler-wasm` with the
engine workspace's `dist` profile, with the toolchain `tools.env` names and
the `wasm32-unknown-unknown` target, and copies the module into `dist/`.

- `test/transcript.test.ts` replays every transcript rules-dev's replay
  names (`rules-dev/tests/transcript.rs`, with its floors) over bun:sqlite,
  in memory and in a file.
- `test/session.test.ts` runs rules-dev's store session and holds each
  answer to `runtime/engine/testdata/rules-dev/session.json`, which
  `rules-handler-wasm/tests/session.rs` records from the Rust host.
- `test/crosshost.test.ts` builds `superschematic-dev` (its `server` and
  `postgres` features) when cargo is on `PATH` (or takes
  `SUPERSCHEMATIC_DEV_BIN`) and reads SQLite files across the two hosts,
  both ways; `test/crosshost-postgres.test.ts` does the same with Postgres
  schemas.
- `test/async-stores.test.ts` runs the store session, the fences, shared
  rows and the queues over `MemoryStore`, D1 (a D1-shaped database over
  bun:sqlite) and Postgres, and a request whose read another writer moved
  on D1. The Postgres tests run on
  `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`, each in a schema of its own,
  and pass saying so without it.
- `runtime/http/typescript/test/workerd/fixtures/rules-handler-d1` runs the
  library in a Worker over `MemoryStore` and workerd's own D1, under that
  package's `scripts/workerd-test.mjs`.
- `test/http.test.ts`, `test/store.test.ts`, `test/load.test.ts` and
  `test/example.test.ts` hold the routes, the event stream, the tools, the
  store's fences, the loader and `examples/serve.ts`; `test/node.mjs` runs
  the entry under Node over `node:sqlite` (and `./postgres` over `pg` when
  the database URL is set), and holds the entry and `./d1` to importing
  nothing.
