---
title: Live data lake (lake)
description: Expose a DB service's tables, read-only, to an external query engine over two HTTP routes, a manifest and a parameterized query, generated for TypeScript and Rust servers.
sidebar:
  order: 5.62
---

The official `lake` extension (`extensions/lake`, linked in the installed
`superschematic` binary) lets an external query engine read a DB service's
tables live, over HTTP, without an export pipeline (#1200). For each DB
service it is enabled on, the build writes a manifest of the service's
tables and the code that serves it. The protocol has two routes:

- `GET /.well-known/superschematic-lake` answers the manifest: each table,
  its columns and their types, its primary key, and a revision hash;
- `POST /_lake/query` takes a table, columns, filters and a limit, and
  answers rows, through one parameterized `SELECT` the runtime compiles.

Both runtimes serve the same wire protocol:
`@superschematic/http-runtime/lake` over Hono, which bundles for Workers
and workerd, and `superschematic_http_runtime::lake` over Axum. Each
compiles SQL for SQLite (`?` placeholders, D1 included) or Postgres
(`$1`).

| Built | Not built yet |
| --- | --- |
| the manifest, the query route and Bearer authentication, in TypeScript and Rust | mounting: the generated files are not wired into a generated server, and your entrypoint mounts them |
| `[extension.lake]` and a DB service's `outputs.lake` | a table's `@table("…")` name or a field's `@column("…")` name: the manifest names each table and column by its type's and field's name in snake case |
| `eq`, `ne`, `gt`, `gte`, `lt`, `lte`, `in`, `is_null`, `is_not_null` filters, and a row cap | ordering, offsets, joins and aggregates |

## 1. Enable it

`[extension.lake]` in `superschematic.toml` sets the defaults. Unknown keys
are refused.

```toml
[extension.lake]
enabled = true
dialect = "postgres"
max_rows = 5000
exclude_tables = ["audit_entry"]
```

| Key | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Generate for every DB service that has no `outputs.lake` of its own. |
| `dialect` | `sqlite` | `sqlite` or `postgres`: the placeholders the query route compiles. |
| `manifest_path` | `/.well-known/superschematic-lake` | The manifest route. Must start with `/`. |
| `query_path` | `/_lake/query` | The query route, and the manifest's `queryEndpoint`. Must start with `/`. |
| `max_rows` | `10000` | The most rows one query answers. Must be at least 1. |
| `exclude_tables` | `[]` | Tables left out, by type name or snake-case name, case-insensitively. |

A DB service turns it on or off for itself with `outputs.lake` in its
config. `"enabled": false` leaves the service out whatever the TOML says.
Its other keys override the TOML's, and its `excludeTables` adds to
`exclude_tables`:

```json
{
  "name": "prospect-tracker-db",
  "kind": "DB",
  "outputs": {
    "lake": {
      "enabled": true,
      "dialect": "sqlite",
      "excludeTables": ["internal_tokens"]
    }
  }
}
```

## 2. What the build writes

For each enabled DB service, the build writes
`<output-root>/lake/<service>/`:

| File | What it holds |
| --- | --- |
| `manifest.json` | the manifest the route answers |
| `lake.ts` | `LAKE_MANIFEST`, `LAKE_MANIFEST_PATH`, `LAKE_QUERY_PATH`, `LAKE_MAX_ROWS`, and `createAppLakeRoutes(execute, options)`, a Hono app over `createLakeRoutes` |
| `lake.rs` | the same constants, `lake_manifest()`, `app_lake_handler(executor, bearer_token)` and `app_lake_router(handler)` (feature `server`), over `superschematic_http_runtime::lake` |

What the manifest lists:

- every DB table type of the service, sorted by name, except an excluded
  one and one with no column left;
- each field as a column, except a `@secret` field, a to-many or
  many-to-many relation, and a virtual field. A to-one relation's column
  is its name with `_id`;
- the fields marked as the key as `primaryKey`, and a column named
  `updated_at` as `updatedAtColumn`;
- each column's type: `boolean`, `int64`, `float64`, `timestamp`
  (`Temporal.DateTime`), `date` (`Temporal.Date`), `json` (a JSON field,
  an array, a map or `Generic.JSON`), else `string`; and the scalar it
  came from as `scalarRef`, with `nullable` for a field that is not
  required;
- `protocolVersion` `"1"`, the service's name, the dialect, the query
  route, and `revision`, 16 hex characters of the SHA-256 of the tables,
  which changes when a table or column does.

## 3. Serve it

The routes refuse every request without `Authorization: Bearer <token>`
matching the configured reader token, compared in constant time, with 401
and `WWW-Authenticate: Bearer error="invalid_token"`. With no token
configured, every request is refused. The manifest and a query's rows are
answered with `Cache-Control: no-store`.

In TypeScript, give `createAppLakeRoutes` an executor and a token, and
mount the app it returns. `sqlDatabaseLakeExecutor(db)` runs the query on a
`SqlDatabase` (D1, or `openSqlite` under Bun); `pgPoolLakeExecutor(pool)`
on a `pg` pool:

```ts
import { pgPoolLakeExecutor } from '@superschematic/http-runtime/lake';
import { createAppLakeRoutes } from './dist/lake/prospect-tracker-db/lake';

app.route('/', createAppLakeRoutes(pgPoolLakeExecutor(pool), {
  bearerToken: process.env.LAKE_READER_TOKEN,
}));
```

`verifyBearerToken(token)`, in place of `bearerToken`, decides a token
with a function of your own.

In Rust, implement `LakeQueryExecutor`, whose `query(sql, params)` returns
the rows as maps of column name to JSON value, and merge the router:

```rust
let handler = lake::app_lake_handler(Arc::new(MyExecutor { pool }), reader_token);
let app = app.merge(lake::app_lake_router(handler));
```

## 4. The query route

The body is JSON:

```json
{
  "table": "deal_note",
  "columns": ["id", "note", "updated_at"],
  "filters": [
    { "column": "active", "op": "eq", "value": true },
    { "column": "prospect_id", "op": "in", "values": ["p1", "p2"] }
  ],
  "limit": 100
}
```

The runtime checks the table and each column against the manifest, quotes
each identifier after checking it is a plain SQL name, binds every value
as a parameter, and appends `LIMIT`: the request's `limit`, at most
`max_rows`, or `max_rows` without one. No `columns` selects every column of
the table. `in` takes 1 to 500 values. A filter value must be a string,
number, boolean or null for `sqlDatabaseLakeExecutor`.

The answer names the columns and gives each row as an array in their
order:

```json
{
  "table": "deal_note",
  "columns": [
    { "name": "id", "type": "string", "scalarRef": "Identity.UUID", "nullable": false },
    { "name": "note", "type": "string", "nullable": false },
    { "name": "updated_at", "type": "timestamp", "scalarRef": "Temporal.DateTime", "nullable": false }
  ],
  "rows": [["8b1c…", "Called back", "2026-12-01T10:00:00Z"]]
}
```

| Status | `error` | When |
| --- | --- | --- |
| 400 | `invalid_request` | the body is not JSON, or names no table |
| 404 | `unknown_table` | the table is not in the manifest |
| 400 | `unknown_column`, `unknown_filter_column`, `invalid_identifier` | a column the table does not list, or a name that is not a plain identifier |
| 400 | `missing_filter_value`, `missing_filter_values`, `too_many_filter_values`, `invalid_limit` | a filter or limit the route does not take; in TypeScript also `unsupported_filter_op`, and `invalid_filter_value` from `sqlDatabaseLakeExecutor` |
| 500 | `query_failed` | the database refused the query; the answer does not say why |

In Rust, a body that does not decode as a query, an unknown `op` among
them, is refused by Axum's JSON extractor, with its own status and text,
before the token is checked.

The routes read only what the manifest lists, but they read every row of
it: no tenant, owner or permission check of the API applies. Give the
reader token only to a reader that may see every row of every listed
table, and leave out with `exclude_tables` what it may not.
