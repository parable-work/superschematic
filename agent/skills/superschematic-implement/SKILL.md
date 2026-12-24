---
name: superschematic-implement
description: Write the handler code of a superschematic server in TypeScript, Go or Rust with the generated repositories, declared queries and runtime helpers instead of raw SQL, hand-built callers and hand-made responses. Use when filling in a generated Implementations, Deps or Constructor, an operation body, a @job, a @worker, a webhook or an import script in a project with a superschematic.toml, or when a handler calls db.query, withBehaviorCaller or asSystem, converts a UUID, or answers its own status code.
---

# Writing handlers

A handler holds what no declaration says. Most of the code an agent writes in one is code the runtime already has.

## First, check that you need one

| The operation | Declare |
| --- | --- |
| Creates, reads, lists, updates or deletes a row | `@tableOperation()` |
| Moves a row through states, or takes a comment, an approval, a lease | A behavior and `@behaviorOperations(Table)` |
| Joins or totals | `@query` in the DB service, then a one-line handler that calls it |
| Runs work after a write | `@queue` and `@worker`, or `Reactions` |

`superschematic catalog capabilities` lists the rest. When one fits, change the schema and write no handler.

## Then, ask the binary what a handler can call

```sh
superschematic catalog runtime --language typescript   # or go, rust
```

Each entry has the helper's signature and when to use it. Read it before writing a helper of your own.

## Write it

1. Build with `--scaffold`, and fill in the stubs. The generated interface is the contract: do not change its types.
2. Read and write through `deps.orm`. It acts as the caller, and keeps `@audience`, tenancy, soft delete and version checks.
3. Put two writes that stand or fall together in `deps.orm.transaction(...)`, and use only `tx` inside it.
4. Run a behavior's operation as the caller, so that its own permissions are checked:

   ```ts
   behaviorOperation(() =>
     deps.orm.withBehaviorCaller(behaviorCaller(ctx)).transaction(async tx => { ... })
   )
   ```

5. Throw the runtime's problems (`notFound()`, `conflict("...")`), and let the rest be a 500. Inside `behaviorOperation(() => ...)` a repository's `NotFoundError` is a 404 and its `VersionConflictError` a 409; outside it both are a 500. A taken unique key is a 500 in either place: catch it and throw `conflict("...")`.
6. Test it through the generated SDK or router, not by calling the function.

## What goes wrong

| Written | Because | Write |
| --- | --- | --- |
| `deps.db.query("SELECT ... FROM ticket")` | It skips the audience, the tenant and the transaction | A repository call, or an `@query` |
| `withBehaviorCaller({ subject: ctx.principal.subject, permissions: ... })` | It drops the permission matcher, the calling service and who the caller acts for | `withBehaviorCaller(behaviorCaller(ctx))` |
| A base62 id in raw SQL | Postgres compares the hyphenated form | `uuidToDb(id)` in, `{ decode: table }` or `uuidFromDb` out |
| `asSystem()` in a route | It reads past every row's audience | `deps.orm`. Keep `asSystem()` for jobs, workers and webhooks |
| An import of `../../shared/x.ts` | The image holds the package alone, so the server would not start | Move the code in, or depend on it as a package |
| A length or format check in the handler | The route, the SDKs and the forms do not know it | `Validate<T, {...}>` in the schema |
| `UPDATE ... SET created_at` in an import | The write skips the table's rules | `createOne(input, { import: { createdAt, updatedAt } })`, with the table's `importPermission` |
| `fetch` to another service of the project | It has a generated client | `calls: [ThatApi]`, then `deps.thatApi` |

## Before you stop

```sh
superschematic audit code
superschematic check --strict
```

`audit code` finds the first two rows of the table above, and the fifth. When a finding is right to keep, say why on the line above it:

```ts
// superschematic-audit-ignore raw-sql: pg_stat_statements is no modeled table
```

More: the [TypeScript handler cheat sheet](https://parable-work.github.io/superschematic/guides/handler-cheat-sheet/).
