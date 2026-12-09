# Data, queries, storage, and schema rules

Read this when modeling DB tables, custom SQL reports, projections, concurrency guards, encryption, files, version graphs, or SQLite/D1 targets.

## Tables, queries, and projections

- Every plain class in a DB schema is a table; give each one a `@key`. A `@jsonField` class, a `@queue` message, a `@projection`, a `@query` class and the params/row types it names are not tables; a class that implements a behavior or types a field as one stays a table. A table the build fills takes no `@key` and is usually empty (`@accessGrants()`, `@accessLog()`, `@notifier(...)`, `@channelIdentities()`, `@conversations(...)`, `@runRequests()`, `@agents(...)`, `IdempotencyKey implements IdempotencyKeys`).
- **Scalars before constraints, constraints before code.** Choose a superscalar type first (`superschematic catalog scalars`): it brings parsing, normalizing, validation, and SQL type everywhere. `Validate<T, {...}>` adds ranges, lengths, and patterns. Handler code is for rules spanning fields or rows.
- **No raw report SQL strings on the pool.** Declare aggregates, time series, or joined lists as `@query<Params, Row>({ sql })` in the DB schema, callable as `orm.queries.<name>(params)`. Run `superschematic queries verify schemas/services/<db>` after changing a query, a table/projection it reads, or a constant it interpolates: it prepares each on Postgres (and SQLite when listed) and updates `queries.lock` (required current by `check` and `build`). Postgres-only SQL (`ANY`, `::uuid[]`) declares `dialects: ["postgres"]`.
- **Share SQL filters via constants:** interpolate a `const` string or template literal of constants in the schema file or an import (`WHERE ${DASHBOARD_FILTER}`); `+` and calls are refused. Use `returns: "one"` or `"optional"` for single-row reports.
- **Relations and projections over manual joins:** repository reads include nested relations (`include: { category: { include: { parent: true } } }`, Go's nested `Fields`) and filter through to-one relations (`anyOf`/`allOf`). Use `@projection` for flat list views with its own repository and `searchText` over `@searchField`s; set `materialized: true` (recomputed by `refresh()`) instead of a materialized view in `@rawSql`.
- **`@projection` migration stamps:** `migration` names the migration pair for custom migration runners (stacks ignore it). Commit `projections.lock`; after the first build, changing a projection (including doc comments) fails `check` until you update the stamp or run `superschematic build <db-dir> --rewrite-migration <stamp>` while unapplied.
- **Seed rows:** starting rows for lookup/config tables belong in `@seedRows<T>([...], { key })` rather than a seed script: migrations insert each once without overwriting edits.
- **Required date/time columns:** no default unless `createdAt`/`updatedAt`. Declare `Default<Temporal.DateTime, "now">` (or `Temporal.Date`) when insert time is desired.
- **Variant unions:** for a field whose shape depends on a sibling enum field, declare `export type StepResult = Variant<"kind", { verify: VerifyResult; review: ReviewResult }>` from `@superschematic/schema` (D149) with `result?: StepResult` beside `kind: StepKind` (each member a `@jsonField` class in DB schemas). Refused as lists, maps, arguments, or results; do not use `@behavior("Variants", ...)` on a table or view.

## Concurrency, state machines, and upserts

- **`@stateMachine` (D118):** for a status enum no writer may move out of order and that needs no permission, attach `@stateMachine<T>({ field, transitions, terminal, fromNull? })` from `@superschematic/schema`. A DB trigger enforces transitions on updates (including raw SQL). Check generated helpers (`canTransitionState` / `StateTerminal`) before writing to answer 409 yourself (`@tableOperation` updates surface trigger refusals as 500). Not allowed on Workflow fields or `@queue` classes.
- **`@fenced` (D119):** for compare-and-set counters, mark the table `@fenced<T>({ field: "version", covers?: [...] })` on a required `Default<Generic.Int64, 0>` field. Generated repositories bump the fence automatically; raw SQL must `SET version = version + 1`. Split multi-writer rows with disjoint `covers` lists. Do not cover `onDelete: "SET NULL"` relations or put `@fenced` on behavior tables, `@queue` classes, or version-graph members. On `@optimistic` SQLite tables, a fence must declare `covers`.
- **`@optimistic` (#1054):** for whole-row optimistic concurrency, mark the table `@optimistic`, project `_version: Generic.Int64` (not `@virtual`) on the API `@source` view, and send `{ ifMatch: row._version }` (`If-Match`). TypeScript update/delete `@tableOperation`s return 409 on stale versions. Never put `_version` in create/update bodies.
- **Batch upserts & vector search:** use `upsertMany(inputs, on, fields, { onlyIfChanged: true })` (Go `UpsertMany`, Rust `upsert_many` including SQLite) or `upsertOneResult` so unchanged rows keep `updatedAt` and skip `@enqueueOnChange`. Use `nearest(..., { iterativeScan: 'relaxed_order' })` when selective filters narrow vector results.

## Encryption, identity helpers, references, files, and version graphs

- **`Encrypted<T>` and `@blindIndex`:** `Encrypted<T>` from `@superschematic/db` supports strings (`v1`) and non-strings (`v2` canonical JSON) across Go, TS (Node/Bun/D1), and Rust ORMs. Add `@blindIndex` for equality lookups (`eq`, `in`, `isNull`) via HKDF+HMAC-SHA256 `<col>_bidx` columns (survives key rotation/`reencrypt`; refuses range/substring/sort).
- **`Mergeable` and `Aliased` (D147):** implement `Mergeable` on deduplicatable tables (`orm.<t>.mergeInto({ from, into })` repoints all referencing FKs in one tx; copy fields onto `into` first). Type renamed/aliased identifiers as `Aliased<string>` (or `{ normalize: "slug" }`) instead of manual alias tables.
- **`@references` and `@attachments` (D154, #933):** declare polymorphic links (`orm.references`: `add`, `of`, `referencedBy`) and files (`orm.attachments`: `begin`, `complete`, `file`, `release`) on the table. Magic bytes, pixel caps, EXIF stripping, BlurHash/thumbnails (`FileProcessor`), and release GC are handled automatically; browsers upload directly to signed URLs (configure bucket `cors` per environment, D148). Use `contentAddressed: true` on a Bucket service for SHA-256 deduplication (D142); plain buckets support `put(..., { ifAbsent: true })`.
- **Version graphs (D137–D139):** `@versionGraph` on the root, `@graphMember({ graph, parent?, order?, released?, conflictUnit?, conflictGroups? })` on members, and `@graphOperations(Root)` on an empty API class for routes, SDKs, and MCP tools (`reference/version-graphs/`).

## SQLite, D1, and read replicas

- **SQLite/D1:** a TypeScript API over a `sqlite`-first DB gets `Deps.orm` over SQLite (`stack dev`) and D1 (Workers). Because D1 has no interactive transactions, `orm.transaction(fn)` commits per statement; group atomic writes with `deps.db.batch([...])`.
- **Go read replicas (D150):** use `ConnectWithPools(primary, replica)` with `ReadOnly()` / `ReadOnlyTransaction`; mark projections withdrawn by writes `replica: false`. TypeScript ORM has no replica routing.

## Module boundaries & doc comments

- `schema.config.ts` imports only `@superschematic/schema-config` and other services' **sentinels** (`src/service.generated.ts`, exported from `src/index.ts`; commit both).
- Schema files import only authoring packages allowed for their kind, `superscalar`, and other service packages. DB schemas cannot import `@superschematic/api`; API schemas cannot import `@superschematic/db`.
- Outputs must align: a server/SDK in a language requires `outputs.types` in that language; every DB requires Go types.
- The comment directly above a declaration becomes its docs across languages, OpenAPI, and SQL `COMMENT ON`; leave a blank line below section banners.
