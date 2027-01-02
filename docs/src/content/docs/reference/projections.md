---
title: Projection views
description: Declare a read-only SQL view over DB tables with @projection, @join and @column; what the sql generator writes for it, outputs.sql, and what verification refuses.
sidebar:
  order: 3
---

A projection is a read-only relation over tables of the same DB schema,
declared once as a class. The `sql` generator writes the Postgres view,
the migration that creates it, and an Arrow schema and docs file for its
readers, all from that declaration. A projection is never a table: the
table DDL and the type generators do not emit it. The Go ORM and the
TypeScript and Rust repositories read it through a read-only repository
with a row type of its own ([Read a projection](#read-a-projection)), and
an API view may take it as its `@source`. A projection may be a
materialized view, which the repositories refresh
([Materialized views](#materialized-views)).

The three decorators come from `@superschematic/db` and are only allowed
in DB schemas.

## Declare a projection

```ts
import { Generic, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { column, join, projection } from "@superschematic/db";
import { Channel, Preference, PreferenceScope } from "./preference.schema";

// Preference values visible to the current account, channel and user.
@projection<Preference>({
  pool: "app",
  name: "preferences",
  migration: "20260902120000",
  where: [
    { column: "base.account", setting: "app.account_id" },
    { column: "base.channel", setting: "app.channel_id" },
    { column: "base.userId", setting: "app.user_id", when: { column: "base.scope", equals: "user" } },
    {
      anyOf: [
        { column: "base.branch", setting: "app.branch_id", optional: true },
        { column: "base.commit", setting: "app.commit_id", optional: true }
      ],
      when: { column: "base.scope", equals: "app" }
    },
    { column: "base.archivedAt", isNull: true },
    { column: "base.hidden", equals: false }
  ],
  collapse: {
    by: ["base.slotKey"],
    order: [
      { column: "base.scope", rank: ["user", "team", "app"] },
      { column: "base.branch", direction: "asc", nulls: "last" }
    ]
  }
})
@join<Channel>("channel", { "channel.id": "base.channel" })
@join<Channel>("branch", { "branch.id": "base.branch" }, "left")
export abstract class AppPreference {
  slotKey: Identity.UUID;
  scope: PreferenceScope;
  @column("base.channel")
  channelId: Identity.UUID;
  @column("channel.handle")
  channelHandle: Identity.Slug;
  @column("branch.name")
  branchName: Nullable<Identity.Name>;
  value: Generic.JSON;
  @column({ function: "app.preference_policy_key", args: ["base.id"] })
  policyKey: Identity.UUID;
}
```

| Part | Meaning |
| --- | --- |
| `@projection<Source>` | The table the view reads, addressed as `base` everywhere in the declaration. |
| `pool`, `name` | The view is created as `"pool"."name"`, so readers address it as `pool.name`. Both are snake_case identifiers. Without a `pool`, the view is created beside the service's tables, in `outputs.sql.sourceSchema` or the `search_path`'s schema, and takes no table's name: a plain view the ORMs read, which binds no setting unless its rules do. |
| `migration` | The 14-digit version stamp of the generated migration pair. Once a build writes the pair, the stamp names those files for good: a changed declaration takes a new stamp, which `check` and `build` name ([The migration stamp](#the-migration-stamp)). |
| `sourceSchema` | The Postgres schema that holds the source table and every joined table, for a database that keeps its tables in more than one schema. It replaces the service's `outputs.sql.sourceSchema` for this view, and a view without a `pool` is created in it. A snake_case identifier (D126). |
| `where` | Row rules, all ANDed, in order. The forms are below. |
| `collapse` | Keeps one row per key: `by` lists the `alias.field` columns of the key (`DISTINCT ON`), `order` ranks the rows that share it and the first wins. |
| `materialized` | `true` creates a materialized view in place of a plain view ([Materialized views](#materialized-views), #664). |
| `replica` | Whether a reader may scan the view on a read replica of its database. Omitted or `true` allows it. `false` is for a view whose rows must not lag a write, such as one that hides rows a write has just withdrawn: the Arrow schema then says `false` in `projection.replica`, and a reader scans the primary (D121). |
| `@join<Table>(alias, on, kind?)` | Another table of the schema. `on` maps `alias.field` equalities; `kind` is `"inner"` (the default) or `"left"`. A left join makes every column read through its alias nullable. An empty `on`, `{}`, joins every row of the table (`ON true`). It is allowed only when the first `where` rule binds the base table's key (its `id`, else its `@key` field) to a setting, with no `optional` and no `when`: the base is then one row, and each joined row appears once, such as a catalog listed for the one account a session reads (D122). |
| Class fields | The view's columns, in order. Each reads `base.<field>` unless `@column` names another `alias.field`, or computes it with `{ function, args }`. |

Every `alias.field` reference names a schema field (camelCase), never a
SQL column. The generator resolves it to the column; a relation field
resolves to its foreign-key column. The declaration never carries SQL.

## Row rules

| Form | Generated as |
| --- | --- |
| `{ column, setting }` | `column = current_setting('setting')::<column type>`. An unset setting makes `current_setting` raise, so the view fails closed. |
| `{ column, setting, optional: true }` | `column = NULLIF(current_setting('setting', true), '')::<type>`: an unset or empty setting matches no row. Meant for `anyOf`, where another binding can admit the row. |
| `{ anyOf: [binding, binding, ...] }` | The bindings ORed. Two or more; each carries `column`, `setting` and `optional` only. |
| `{ column, isNull: true }`, `{ column, notNull: true }` | `column IS null`, `column IS NOT null`. |
| `{ column, equals: literal }` | `column = literal`. The literal's type follows the column: a member of an enum column, a boolean, a number or a string. |
| `{ function, args, requiredSettings }` | Every listed setting is set and non-empty, and `"schema"."function"(args...) IS true`. The function belongs to a hand-written migration. |
| `{ column, inFunction, requiredSettings }` | Every listed setting is set and non-empty, and `column IN (SELECT "schema"."function"())`. The function takes no arguments and returns the set of values a row may hold, so Postgres runs it once per scan, not once per row as a function rule's call. It belongs to a hand-written migration (D127). |
| any form with `when: { column, equals }` | `(column IS DISTINCT FROM 'equals' OR rule)`: the rule applies only to rows whose guard column equals the literal. |

A setting is a dotted custom Postgres setting (`app.account_id`); a
dotless name is reserved for server settings. The setting's cast follows
the column type (`uuid`, `bigint`, `integer`, `boolean`, `timestamptz`,
`date`; text-like columns compare as text).

## Columns

A column keeps its source column's type: the declared type must be the
source field's scalar or enum (for a relation field, the target table's
key type), with the same array-ness. A column over a nullable field or a
left join must be `Nullable<T>`. A computed column (`@column({ function,
args })`) declares the function's result type and nullability; the
generator does not read the function's signature.

A `JsonField<T>` column is the one exception to the type rule. The table
stores `T` as one JSON value, whether `T` is an object, a list or a map,
and the view shows that value as stored. The column is declared as
`Generic.JSON`, never as `T` and never as a list:

```ts
// The table: holds: Nullable<JsonField<HoldPeriod[]>>
holds: Nullable<Generic.JSON>;
```

A projection column carries only a name, a type, nullability and
`@column`. Table decorators and wrappers (`@key`, `@unique`,
`Relation<...>`, `Default<...>`, ...) are refused, and so is a map column.

## What the sql generator writes

For a DB service with projections, `superschematic build` writes, next to
the table DDL in `<out>/sql/<service>/`:

| File | What it is |
| --- | --- |
| `create.sql`, `drop.sql` | The view is created after the tables, in `CREATE SCHEMA IF NOT EXISTS "pool"` when it has a pool, and dropped before them. |
| `<migrationsDir>/<stamp>_<pool>_<name>_projection.up.sql` | Creates the schema of a pool, drops the view if it exists and creates it. Re-runnable. A view without a pool is `<stamp>_<name>_projection`. |
| `<migrationsDir>/<stamp>_<pool>_<name>_projection.down.sql` | Drops the view. For a view whose declaration took a new stamp, and whose earlier pair is in the service's own `outputs.sql.migrationsDir`, it replays the earlier stamp's up statements instead, so a rollback past this stamp leaves the earlier view, not none (D128). |
| `projections/<pool>.<name>.arrow.json` | The view's Arrow schema in arrow-rs serde form: one field per column with its Arrow type, nullability and metadata, and schema metadata naming the view and its settings. `<name>.arrow.json` for a view without a pool. |
| `projections/<pool>.<name>.docs.json` | The view's address, description, settings, collapse key and columns (source, scalar or enum, SQL and Arrow type, nullability, description), for a catalog page. |

A [migration plan](/superschematic/reference/migrations/) creates,
replaces and drops the view too, as `viewOwner` when one is set, so a
database that `superschematic-migrate` migrates gets the view from the plan
rather than from the pair. A plan that drops the view, or changes the
columns it publishes by name, type or order, marks that step
`api-breaking`: the Arrow schema is the readers' contract.

### The migration stamp

The pair is for a migration runner of your own, golang-migrate or one
like it, which applies a directory of versioned files: set
`migrationsDir` so the pair lands beside the service's hand-written
migrations, and commit it. A stack never reads the pair: its plan
creates the view from the model, so `stack dev` and a deploy do not
depend on the stamp.

Such a runner applies each version once and never reads its file again,
so the files a stamp names must never change. The first build that writes
a stamp's pair records it in `projections.lock`, beside the schema
config: the stamp, the projection, and a hash of the two files' names and
bytes. Commit it with the service. From then on, a projection whose pair
would differ under that stamp, from a new column, a changed rule or
join, a reworded doc comment (the view's `COMMENT`), another
`viewOwner` or `sourceSchema`, or a compiler that writes other DDL, fails
`check` and `build`, which writes nothing:

```
projection TransactionListRow changed under its migration stamp 20261028120000, which projections.lock records as built, and an applied migration is never rewritten: give it a new stamp, migration: "20261028120001". While no database has applied 20261028120000, `superschematic build schemas/services/finances-db --rewrite-migration 20261028120000` writes its files again and records them instead
```

The next stamp is one second after the latest the service knows: the
stamp itself, every stamp the lock records, every stamp the service
declares and, with `migrationsDir`, every version of a migration file
there, so a runner that only moves forward applies it. Two projections
refused at once take one each. A stamp stays in the lock after no
projection declares it: a database may have applied it.

With no lock entry for a stamp, a pair already in `migrationsDir` is the
record: a build refuses to write other bytes over it.

A projection never built has no record, so iterating before the first
build costs nothing. After it, while the stamp is applied nowhere but a
database you can build again, `superschematic build <service-dir>
--rewrite-migration <stamp>` writes the pair again and records it in place
of the old one; otherwise take the next stamp.

The view is created `WITH (security_barrier = true)`, so a function in a
reader's query cannot observe rows the rules exclude (a materialized view
has no such option, and binds no setting). The view's comment
and each column's comment come from the class and field comments. Column
order is the declaration's and is the Arrow contract.

A column's SQL type maps to Arrow as follows; any other type fails the
build rather than being guessed:

| SQL | Arrow |
| --- | --- |
| `UUID`, `TEXT`, `CITEXT`, `VARCHAR(n)`, `CHAR(n)`, `JSONB`, `JSON`, `LTREE` | `Utf8` |
| `BIGINT` / `INTEGER` / `SMALLINT` | `Int64` / `Int32` / `Int16` |
| `DOUBLE PRECISION`, `NUMERIC` / `REAL` | `Float64` / `Float32` |
| `BOOLEAN` | `Boolean` |
| `TIMESTAMPTZ` / `TIMESTAMP` | `Timestamp(Microsecond, "UTC")` / `Timestamp(Microsecond, None)` |
| `DATE` / `TIME` / `BYTEA` | `Date32` / `Time64(Microsecond)` / `Binary` |
| `T[]` | `List<item: T>` |

The naming file's
[`sql.projection_timestamptz`](/superschematic/reference/naming/#sqlprojection_timestamptz)
`= "naive"` gives a `TIMESTAMPTZ` column no zone either.

### Arrow metadata

Every key starts with the naming file's
[`metadata_key_prefix`](/superschematic/reference/naming/#metadata_key_prefix)
(`superschematic.` by default); the rest is fixed.

| Key | On | Value |
| --- | --- | --- |
| `<prefix>projection.source` | every field | the `alias.field` the column reads, or `schema.function(args)` |
| `<prefix>scalar.canonical_name`, `.flat_name`, `.primitive`, `.sql_type`, `.json_schema_type`, `.format`, `.max_length`, `.min_length`, `.pattern` | scalar fields | the scalar's identity and constraints; the last five only when set |
| `<prefix>enum.name`, `<prefix>enum.values` | enum fields | the enum and its serialized members, comma-separated, resolved in dependency schemas too |
| `<prefix>projection.pool`, `.name`, `.relation`, `.view`, `.schema`, `.type`, `.migration` | schema | where the view lives and which declaration it came from |
| `<prefix>projection.settings` | schema | every setting the view reads, comma-separated, in first-use order |
| `<prefix>projection.optional_settings` | schema | the subset a reader may leave unset |
| `<prefix>projection.rows` | schema | `one` when the view collapses, `all` otherwise |
| `<prefix>projection.replica` | schema | `false` when the declaration says `replica: false`, so a reader scans the primary; `true` otherwise |

A reader sets every required setting (`SET LOCAL` or `set_config(name,
value, true)` in the scan's transaction) before it reads the view.

To capture what a view serves without reading the view, the naming file's
[`[go.projection_capture]`](/superschematic/reference/naming/#goprojection_capture)
table has the Go types package write two functions (D168): the `SELECT`
each view's migration wraps, by the relation a reader queries
(`scope.notes`), and each view's `uuid` columns. It lists the views whose
one setting is the table's `setting`, in its `pool` when it names one.

### Materialized views

`materialized: true` writes `CREATE MATERIALIZED VIEW` in `create.sql`,
the migration pair and a migration plan, with a unique index on the
view's key column, so a refresh can run concurrently (#664). The rows
are those of the last refresh, so its rules are literal ones alone
(`isNull`, `notNull`, `equals`): the build refuses a rule that binds a
setting, a function rule and an `anyOf`, since no reader's session is
there when it refreshes. It also needs a key column
([Read a projection](#read-a-projection)) that is required. A plan
drops and recreates the view to change it, and turns a plain view into
a materialized one and back.

Nothing refreshes it on its own. Each repository of a materialized
projection has a refresh, on Postgres:

```ts
await deps.orm.categoryTotalsRow.refresh({ concurrently: true });
```

```go
err := db.CategoryTotalsRow().Refresh(ctx, &orm.ProjectionRefreshOptions{Concurrently: true})
```

```rust
repos.category_totals_row()?.refresh(true).await?;
```

`concurrently` runs `REFRESH MATERIALIZED VIEW CONCURRENTLY`, which
leaves the view readable while it refreshes and cannot run inside a
transaction. A service that lists `sqlite` has no projection at all
([`outputs.sql`](#outputssql)).

## Read a projection

A projection whose columns include its source table's key, or the one
column it collapses by, is read through a read-only repository in both
ORMs and in Rust's (D90, #589). That column is the view's key: what `getOne` reads by and a
page's keyset places a row by, so it must identify a row, as a join on
another table's key keeps it doing. A projection with neither has no
repository.

The row is the projection's class, its members the class's fields, typed
as a table's fields are; the filter holds each column's conditions by its
type, as a table's filter does, with `allOf` and `anyOf`, and a page sorts
by the key or a column of one value of text, a number or a time that is
never null.

```ts
const page = await deps.orm.transactionListRow.findPage(
  { anyOf: [{ categoryId: { in: ids } }, { parentCategoryId: { in: ids } }], providerName: { eq: 'First Bank' } },
  { sort: { field: 'date', desc: true }, limit: 50 }
);
```

A projection keyed by its source table's key, over a source with
`@searchField` fields, has `searchText` (`SearchText` in Go), which keeps
the rows whose source row holds each word of the text, in any case, as the
source's own filter's `searchText` does
([Text search](/superschematic/guides/database-tables/#text-search)). It
is one condition, the view's key in the keys of the source's rows whose
`search_text` holds every word, which the source's trigram index serves:

```ts
const page = await deps.orm.transactionListRow.findPage(
  { searchText: q, allOf: [{ anyOf: [{ categoryId: { in: ids } }, { parentCategoryId: { in: ids } }] }, { amount: { lt: 0 } }] },
  { sort: { field: 'date', desc: true }, limit: 50 }
);
```

The words match the source's search fields, and those of each joined
table that has `@searchField` fields (#676), whatever columns the view
holds; a projection column is no search field of its own. A projection
keyed by the column it collapses by has `searchText` too: a row matches
when the source row its collapse keeps holds the words, so a row the
collapse leaves out, or a rule keeps out, never matches. The Go,
TypeScript and Rust repositories write the same condition.

| | TypeScript | Go |
| --- | --- | --- |
| Row | `TransactionListRow`, in the types package's `./orm` entry | `orm.TransactionListRow`, a struct of the ORM's package |
| Repository | `deps.orm.transactionListRow`, and `tx.transactionListRow` in a transaction | `db.TransactionListRow()`, and `orm.TransactionListRowIn(tx)` in a transaction |
| Reads | `getOne`, `getManyByIds`, `findOne`, `findMany`, `findPage`; `select` too | `GetOne`, `FindOne`, `FindMany`, `FindPage`; `Fields` too |

In Go a read selects columns as a table's does (#664):
`orm.TransactionListRowFields` flags each column, `Fields` on the find
and page options and on `GetOne`'s optional
`*orm.TransactionListRowGetOptions` reads those alone, and an empty
selection reads every column. In Rust the repository is
`repos.transaction_list_row()?`, with `get_one`, `find_one`, `find_many`
and `find_page`, on Postgres.

Each runs the same statements over the view. A reader of a view whose rules
bind settings sets them first, in the transaction it reads in:
`tx.exec("SELECT set_config('app.account_id', $1, true)", [id])`.

An API view may take a projection as its `@source`, as it takes a table:
each of its fields is held to the projection's column of its name and
type.

A [declared query](/superschematic/reference/declared-queries/) may read a
plain view, as `FROM transaction_list li`, for the aggregates and joins a
repository does not express. `queries.lock` holds such a query to the
projection's model, its joins, rules and columns, so changing the
projection makes the query one to verify again, and a column of a
required field counts as never null (D95).

## `outputs.sql`

The DB kind's `sql` output has no switch; the DDL is implied by the kind.
Its `outputs.sql` block places and owns the projection migrations, and
lists the databases the DDL is written for:

```ts
export default defineConfig({
  name: "shop-db",
  kind: SchemaKind.DB,
  outputs: {
    sql: { migrationsDir: "migrations", viewOwner: "shop_view_owner" }
  }
});
```

| Key | Meaning |
| --- | --- |
| `migrationsDir` | Where the migration pairs are written, relative to the service directory, so they land next to the service's hand-written migrations. A build leaves a file that already holds what it would write as it is. Unset keeps them under `<out>/sql/<service>/projections/migrations`. The directory is not build-cache output: commit what the build writes there, with `projections.lock` ([The migration stamp](#the-migration-stamp)). |
| `viewOwner` | The Postgres role the up migration creates the view as: `SET ROLE <viewOwner>` before the view DDL and `RESET ROLE` after it, so the schema's default privileges for that role grant readers their access. The migration runner must be a member of the role, and the role needs `CREATE` on the pool schema and `SELECT` on the tables the view reads. A lowercase identifier. Unset creates the view as the runner. `create.sql` and a down migration that drops the view never switch roles; one that replays an earlier stamp switches as that stamp's up did. |
| `viewOwners` | Per-pool Postgres view owner overrides, keyed by pool schema name (for example `{ admin: "admin_view_owner" }`). When a projection's `pool` appears here, its migration switches to that role instead of `viewOwner`. Pools absent from the map fall back to `viewOwner`. Both pool keys and role values must be lowercase identifiers. |
| `sourceSchema` | The Postgres schema that holds the tables the view reads. The view selects `<sourceSchema>.<table>` for its source table and every joined table, in `create.sql`, the migration pair and a migration plan, so it does not depend on the migration runner's `search_path`. A lowercase identifier. Unset leaves the tables unqualified. |
| `dialects` | The databases the service is built for: `postgres`, and `sqlite` to also write `<out>/sql/<service>/sqlite/create.sql` and plan SQLite migrations ([Schema migrations](/superschematic/reference/migrations/#sqlite)). The list must hold `postgres`, since the Go ORM the kind always generates runs on Postgres. Unset is `["postgres"]`. A service that lists `sqlite` cannot have projections: SQLite refuses them. |
| `rowRuleViews` | A `security_barrier` view of a table that holds a reader of the database's SQL to a row rule, by the table's type: `{ Note: { by: ["owner"], overridePermission: "notes.admin" } }` or permission-only `{ Ticket: { overridePermission: "tickets.read" } }` ([Row-rule views](#row-rule-views), #1097). Unset writes none unless `defaultRowRulePermission` is set. |
| `defaultRowRulePermission` | When set, generates a permission-only `security_barrier` row-rule view (`<table>_row_rule`) for every eligible DB table not listed in `rowRuleViews`, requiring `app.subject` and this permission in `app.permissions`. Overrides `[sql].default_row_rule_permission` in `superschematic.toml`. Unset writes only explicit `rowRuleViews`. |
| `behaviorWake` | `{ schema }`: the coordination schema that holds the database's behavior wake table, which a worker of many schemas reads to learn which queue is due ([The wake table](/superschematic/guides/api-routes/#one-worker-for-many-schemas-the-wake-table), #1095). Unset writes none. |

An unknown key in the block fails the build, as does a `dialects` list
without `postgres`, with a dialect other than `postgres` and `sqlite`, or
with a dialect twice.

Replacing a view drops the grants on it. Roles, grants on the pool schema,
default privileges and row-level security on the source tables stay with
the service's hand-written migrations; the generator writes the view and
its rules only.

## Row-rule views

A projection is a view you declare: its columns, its joins and its rules
are yours. A row-rule view is a view the build derives from a table and a
row rule: the table's own columns, held to the rows an API's
`@tableOperation({ by, overridePermission })` would reach for the caller
the session's settings name (#1097). `outputs.sql.rowRuleViews` names
the tables and their rules:

```ts
outputs: {
  sql: {
    defaultRowRulePermission: "app.data.read",
    rowRuleViews: {
      Note: { by: ["owner", "sharedWith"], overridePermission: "notes.admin" }
    }
  }
}
```

An entry in `rowRuleViews` may also omit `by` and set only `overridePermission` to create a permission-only view for a shared table. Setting `defaultRowRulePermission` (or `[sql].default_row_rule_permission` in `superschematic.toml`) emits a permission-only view automatically for every eligible table not listed in `rowRuleViews`, skipping internal tables (`IdempotencyKeys`, queues, version-graph bookkeeping tables), `@audience` tables, materialized views, and all-secret tables.

| | A projection | A row-rule view |
| --- | --- | --- |
| Declared by | a `@projection` class | an entry of `outputs.sql.rowRuleViews` |
| Created as | `"pool"."name"`, or `name` beside the tables | `<table>_row_rule` beside the tables |
| Columns | the class's fields, the Arrow contract | the table's, but a secret's and an encrypted one's |
| Rules | `where`, each a setting you name | the row rule's members, over `app.subject`, `app.permissions` and `app.tenant_id` |
| A setting that is unset | raises, or matches no row with `optional` | matches no row, always |
| Migration pair, Arrow schema, docs file | written | none: `create.sql`, `drop.sql` and a migration plan hold it |
| Read by the ORMs | through a read-only repository | no: it is for a reader of the database's SQL |

Both are created `WITH (security_barrier = true)`, and both lose their
grants when a plan replaces them. A row-rule view names its table with no
schema whatever `sourceSchema` says, so apply the DDL with the tables'
schema first on the `search_path`, as `create.sql` needs for its tables.
[A row rule for readers of the database's SQL](/superschematic/guides/api-routes/#a-row-rule-for-readers-of-the-databases-sql)
has the settings, what each member reaches and what the build refuses.

## What verification refuses

The checks run on the IR after every frontend, so a JSON or YAML schema
file that writes `role: Projection` and a `projection` object directly
gets the same answers:

- `@projection` outside a DB schema, or a source or joined type that is
  not a DB table of the same schema;
- `@join` or `@column` without `@projection` on the class, heritage on a
  projection class, or another class decorator on it;
- an `alias.field` that does not resolve, a join alias reused or named
  `base`, or a join whose condition never mentions its own alias;
- a column whose type differs from its source, or one declared required
  over a nullable column or a left join;
- a view name or migration stamp another projection already uses, and a
  view without a pool named as a table of the schema;
- a rule that mixes forms, an `anyOf` with fewer than two bindings or with
  a guard inside one, a setting name without a dot, a function name that
  is not `schema.function`, a literal whose type does not match its
  column, or an order term that mixes `rank` with `direction`/`nulls`.

## Required rules are an extension's policy

The core does not require any particular rule on a view. A deployment that
does, such as a row scope every view must bind, registers a
[check](/superschematic/extending/write-an-extension/#policy-on-what-the-core-writes)
(`RegisterCheck`) on the DB kind and reads its settings from its own
`[extension.<name>]` table. `examples/acme-schematic` requires every
projection's first rule to bind `acme.shop_id`.
