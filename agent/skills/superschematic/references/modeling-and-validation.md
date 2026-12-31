# Modeling, scalar selection, validation, and API hardening

Read this whenever defining or reviewing schema types, DB tables, API inputs/views, query parameters, or `@envVars`.

## Choosing scalars (`superschematic catalog scalars`)

Inspect `superschematic catalog scalars` before typing any field as `string`, `Generic.Int64`, or `Generic.JSON`. A scalar brings parsing, canonical normalization, cross-language validation, OpenAPI format, and the right SQL column type everywhere.

Common intents that already have built-in scalars:

| Need | Scalar | Notes |
| --- | --- | --- |
| TCP/UDP port (`1..65535`) | `Network.Port` | Replaces `Validate<Generic.Int64, { min: 1; max: 65535 }>` |
| Non-negative byte size | `File.SizeBytes` | `BIGINT`, `>= 0`; add `Validate` for an upper cap |
| Bare SHA-256 hex digest | `Crypto.SHA256` | Exact 64 lowercase hex chars (no `sha256:` prefix) |
| Whole-unit duration | `Temporal.Seconds`, `Temporal.Milliseconds`, `Temporal.Minutes`, `Temporal.Hours`, `Temporal.Days` | Signed `BIGINT` — always add `Validate` `min`/`max` when non-negative or bounded |
| ISO-8601 duration / period | `Temporal.Duration`, `Temporal.Period` | Validated ISO-8601 syntax |
| Public HTTP(S) URL | `Network.Url` | Requires `http://` or `https://` **and** a dot in the host |
| Any URI / connection string / local URL | `Network.Uri` | Allows `postgres://`, `redis://`, `s3://`, `http://localhost:8080`, single-label hosts |
| Network addresses & hosts | `Network.IPAddress`, `Network.IPv4`, `Network.IPv6`, `Network.CIDR`, `Network.Hostname`, `Network.Domain` | Validated per RFC |
| URL/path slug | `Identity.Slug` | Lowercase alnum + `-`/`_`, `CITEXT` (case-insensitive) |
| DNS / Kubernetes label | `Network.DnsLabel` | RFC 1123 label (`1..63`, allows uppercase); use `AgentSkill.Name` or `Validate` for strict lowercase kebab-case |
| JWT / PEM cert / SemVer / MIME / filename | `Auth.JWT`, `Crypto.PEMCertificate`, `System.SemVer`, `File.MimeType`, `File.Name` | Built-in format checks |

### Scalar pitfalls to avoid

- **`Network.Url` vs `Network.Uri`:** `Network.Url` rejects `localhost`, single-label service names (`http://api:8080`), and non-HTTP schemes (`postgres://`, `redis://`, `unix://`, `s3://`). Use `Network.Uri` for local endpoints, internal cluster hosts, or non-HTTP URIs; add `Validate<Network.Uri, { pattern: "^https?://" }>` if you want HTTP(S) including localhost.
- **`Crypto.SHA256` format:** accepts bare 64-character lowercase hex only. If an external wire contract mandates a `sha256:` prefix, use `Validate<string, { pattern: "^sha256:[0-9a-f]{64}$" }>` instead.
- **`Crypto.RSAPrivateKey` is RSA-only:** do not use it for Ed25519 or ECDSA private keys; use `Secret<Validate<string, { minLength: 1; maxLength: 8192 }>>`.
- **Signed temporal counts:** `Temporal.Seconds`, `Temporal.Milliseconds`, etc. allow negative numbers and have no upper bound by default. Wrap them: `Validate<Temporal.Seconds, { min: 1; max: 86400 }>`.
- **`Ordering.Rank` is for ordering/priority**, not sequence counters or database row counts.
- **`Generic.StringMap` is unbounded:** prefer `Validate<Record<string, string>, { listMax: 64; maxLength: 256 }>` when entry count or value length must be capped.
- **Tighten scalars with `Validate`:** every scalar composes with `Validate<Scalar, { ... }>` (for example, `Validate<File.SizeBytes, { max: 1073741824 }>` or `Validate<Network.Uri, { maxLength: 2048 }>`).

## Structured fields instead of `Generic.JSON`

Reserve `Generic.JSON` for genuinely open or third-party payloads whose keys are not fixed. Whenever the shape is known:

- Use a **`@jsonField` class** for structured objects (nested inside DB tables or API DTOs).
- Use **`Variant<By, Arms>`** for discriminated unions keyed by a sibling enum/string field.
- Use **`RichText<{ blocks?: [InvoiceCard] }>`** (`guides/rich-text/`, #1348) for a formatted document on a DB table: ProseMirror JSON, checked in every language. Declare a block of your own as a `@block({ content: "none" | "blocks" })` class. A view declares the field as bare `RichText` and takes its column's blocks. Name it in `@searchable`'s `body` to index its plain text, and add `@references` to the table for backlinks from its links. Never turn a text column into one in place, since no cast makes a document: add the field beside it and fill it with the converter (`documentFromMarkdown`), or with `@superschematic/richtext/adopt` from another editor's JSON (`guides/rich-text/#from-a-markdown-column`). Not a key, list, map, `Encrypted` field or argument.
- Use typed **`T[]`** lists or **`Record<string, T>`** maps with `Validate` bounds.

Structured fields get generated types, decoders, OpenAPI schemas, and SDK validation in every target language instead of opaque `any`/`Value`.

## Validation rules (`Validate<T, C>`)

- **Lists (`T[]`):** put list bounds (`listMin`, `listMax`) and element bounds (`minLength`, `maxLength`, `pattern`, `min`, `max`) in one `Validate`: `Validate<string[], { minLength: 1; maxLength: 64; listMax: 50 }>`. Always set `listMax` on untrusted input lists.
- **Maps (`Record<string, T>`):** `listMin` and `listMax` bound the number of map entries; value rules (`minLength`, `maxLength`, `pattern`, `min`, `max`) validate each map value. Map **keys** are not constrained by `Validate` — when keys must satisfy a grammar (such as environment variable names or label keys), either validate keys in the handler or model the input as a bounded list of `{ key, value }` `@jsonField` entries with `Validate` on `key`.
- **Query and path parameters:** wrap `QueryParam<Validate<...>>` and path arguments in narrow scalars or `Validate` (for example, `QueryParam<Validate<Generic.Int64, { min: 1; max: 100 }>>`, `QueryParam<Validate<string, { minLength: 1; maxLength: 128 }>>`).
- **Nullable strings:** `Nullable<Validate<string, { maxLength: 256 }>>` still accepts `""` unless `minLength: 1` (or a non-empty `pattern`) is set. Add `minLength: 1` whenever empty strings are not meaningful.
- **RE2 regex syntax:** `pattern` is validated with Go's RE2 engine (linear-time, ReDoS-safe across Go, TypeScript, Python, and Rust). Lookaheads (`(?=...)`, `(?!...)`) and backreferences (`\1`) are refused at load time. Anchor patterns with `^...$` and enforce multi-rule invariants (such as rejecting `.` / `..` path segments) with RE2 segment patterns plus handler checks where needed.
- **A part of an enum:** `Validate<Channel, { in: [Channel.Email, Channel.Push] }>` lets one field or argument hold some members of a shared enum. Use it instead of a second enum that has to follow the first, or a `CHECK` in `@rawSql`.
- **Rules over several fields:** put them in `@check<T>({ name, when?, require, message })` on the class, not in handler code: `require: { endsAt: { gt: { field: "startsAt" } } }`, `require: { hasValue: { exactlyOne: ["connection", "group"] } }`, `require: { hasValue: { allOrNone: ["closedAt", "closedBy"] } }`. Every validator judges it and a DB table gets a `CHECK`. When a nullable field would decide by being empty, the build stops: name it in `when` with `isNull: false`, or require it. A `@source` input takes over its table's checks whose fields it holds, so do not write them again.
- **Bound untrusted sizes and ceilings:** give inline content/base64 strings a `maxLength`, give resource limits (CPU, memory, disk, concurrency, TTLs, batch sizes) explicit `min` and `max`, and prefer `limit_constants = "on"` in `superschematic.toml` so app code reuses schema bounds instead of duplicating magic numbers.

## Closed vs. open JSON decoding

- **`@strictJSON` (`@superschematic/schema`):** makes every generated decoder (Go, TypeScript, Python, Rust) reject unknown keys and absent/null required fields. Put `@strictJSON` on closed API `*Input` / command classes — especially any input carrying optional safety or concurrency fields (such as version/fence tokens, dry-run flags, or force flags), where a silently dropped typo would bypass the guard.
- `@strictJSON` applies to that class only; annotate nested `@jsonField` input classes individually if they are also closed contracts.
- **`@denyUnknownFields`:** Rust-only equivalent (`#[serde(deny_unknown_fields)]`). Prefer `@strictJSON` for cross-language consistency.
- **`@allowUnknownFields`:** use only for open/evolving external payloads (`@webhook` inputs already decode leniently unless marked `@strictJSON`). Never combine `@allowUnknownFields` with `@strictJSON` or `@denyUnknownFields`.

## API traffic controls and security hardening

Apply traffic decorators from `@superschematic/api` on classes (applies to every route in the set) or individual operations:

- **`@bodyLimit({ megabytes })`:** bound request body size on routes accepting untrusted or potentially large payloads (inline file writes, imports, batch endpoints) so oversized requests fail before decoding.
- **`@rateLimit({ requestsPerMinute, key })`:**
  - Use `key: "ip"` (the default) on `@publicRoute` endpoints to protect unauthenticated routes from abuse.
  - Use `key: "principal"` on expensive mutations (provisioning, exec, uploads, AI/job triggers). Configure `rateLimitStore` in `schema.config.ts` to share budgets across replicas.
- **`@timeout({ seconds })`:** bound request duration on routes calling external services, sandboxes, storage, or heavy queries. The generated clients wait as long as the server works (five seconds more than a `@timeout` over 30), so give them no timeout of your own for it.
- **Path / URL-segment injection defense:** any field interpolated into a filesystem path, URL segment, container/host name, or subprocess argument must use a strict scalar (`Identity.Slug`, `Network.DnsLabel`, `Identity.UUID`) or tight anchored RE2 `pattern` — never bare `string`.

## Tables, views, state machines, subscriptions, and `@envVars`

- **Foreign keys:** use `Relation<ParentTable, { onDelete: "CASCADE" | "RESTRICT" | "SET NULL" | "SET DEFAULT" }>` instead of bare `Identity.UUID` columns whenever a table references another table in the DB schema. A field that stays the ID it is, such as who made a row, is a `ForeignKey<Identity.UserID, User, { onDelete: "NO ACTION" }>`, whose `onDelete` has no default. When both rows have to hold a field equal, say `within: { problem: "problem" }` on either one instead of a composite foreign key in `@rawSql`.
- **Table views:** bind response DTOs backed by a table with `@source(Table)` (marking computed fields `@virtual`) so the compiler catches field or type drift.
- **Status lifecycles:** attach `@stateMachine<T>({ field, transitions, terminal })` on DB tables with a constrained status/state enum (when not using `Workflow`) so illegal transitions are refused at the database trigger layer too.
- **Scoped `@subscribable` watches:** always key `watches` with `{ table, key }` or `{ table, by }` (paired with `@notifyChanges({ by })`) on single-resource or scoped streams — an unkeyed `watches: [Table]` wakes every open stream on any write to `Table`.
- **Hot-path indexes:** add `@index<T>([...])` for frequent lookup, foreign-key, and status-filtering predicates (especially `status` + `updatedAt` or `parentId` + `createdAt`). Write the index of a list in the list's order, `["space", "-editedAt", "-id"]`. A key may be an expression (`{ fields: ["title"], expression: "lower(title)" }`), `include` keeps more values beside the keys, and `includeDeleted: true` makes a unique index hold deleted rows too.
- **Typed `@envVars`:** type configuration fields with enums, `Network.Port`, `Network.Uri` (DB/Redis/local endpoints) or `Network.Url` (public HTTP(S) URLs), `Temporal.Seconds`, `File.SizeBytes`, and `Secret<Validate<string, { minLength: 32 }>>` for signing/encryption secrets — avoid untyped `string` defaults.
