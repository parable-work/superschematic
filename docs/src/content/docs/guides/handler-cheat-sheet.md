---
title: TypeScript handler cheat sheet
description: What a handler of a generated TypeScript server calls to read and write rows, run as its caller, run SQL, and answer a status or a refusal.
sidebar:
  order: 3.1
---

An implementation holds what no declaration says. Before writing one,
check that a [table operation](/superschematic/guides/api-routes/#operations-the-build-serves),
a table's [behavior operations](/superschematic/guides/api-routes/#a-tables-behavior-operations)
or a [declared query](/superschematic/reference/declared-queries/) does
not already serve the route.

This page is the short list for TypeScript. The binary prints it with
each helper's signature, for Go and Rust too:

```sh
superschematic catalog runtime
superschematic catalog runtime --language go
```

## What a handler has

```ts
import { behaviorCaller, behaviorOperation, notFound } from "@superschematic/http-runtime";
import type { Deps, TicketsImplementation } from "@acme/desk-api-api";

export function tickets(deps: Deps): TicketsImplementation {
  return {
    solveTicket: ({ id, input }, ctx) =>
      behaviorOperation(() =>
        deps.orm.withBehaviorCaller(behaviorCaller(ctx)).transaction(async tx => {
          await tx.ticketComment.createOne({ ticketId: id, body: input.reply });
          await tx.ticket.status.transition(id, { to: "solved" });
          return tx.ticket.getOne(id);
        })
      ),
  };
}
```

When a handler runs, the route has decoded and checked its arguments,
authenticated the caller and checked the operation's permissions.

| | |
| --- | --- |
| `deps.orm` | The repositories, one per table, acting as the caller |
| `deps.config` | The service's `@envVars` and the settings its edges derive |
| `deps.<api>` | A generated client of each API the config `calls` |
| `ctx.principal` | Who calls: `subject`, `permissions`. Null on a public route |
| `ctx.signal` | Aborts when the caller goes away or `@timeout` elapses |

## Rows

| To | Call | Not |
| --- | --- | --- |
| Read one, or answer 404 | `behaviorOperation(() => deps.orm.ticket.getOne(id))`, or `findOne` and `throw notFound()` for null | `getOne` outside `behaviorOperation`: its `NotFoundError` is then a 500 |
| Read many | `deps.orm.ticket.findMany(filter, { limit, count: false })` | `SELECT` |
| Write several, or none | `deps.orm.transaction(async tx => { ... })` | Writes one after another |
| Fence a write on the version read | `deps.orm.ticket.updateOneIfVersion(...)` | Read, compare, write |
| Join or total | `deps.orm.queries.customerLoad(params)`, from an [`@query`](/superschematic/reference/declared-queries/) | `deps.db.query(...)` |
| Import a row with its own times | `createOne(input, { import: { createdAt, updatedAt } })` ([Importing rows](/superschematic/guides/database-tables/#importing-rows-with-their-times)) | An `UPDATE` of `created_at` |
| Send a message with a write | `enqueue(tx, OrderPlaced, message)`, from `@superschematic/http-runtime/postgres` | A call after the commit |

## Whom it runs as

| To | Call |
| --- | --- |
| Act as the caller | `deps.orm`. It does already |
| Run a behavior's operation with the caller's permissions | `deps.orm.withBehaviorCaller(behaviorCaller(ctx))` |
| Act for the app, in a job, a worker or a webhook | `deps.orm.asSystem()` |
| Import rows from a script | `orm.asSystem().withBehaviorCaller({ subject: "importer", permissions: ["data.import"] })` |

`behaviorCaller(ctx)` builds the caller a behavior checks its own
permissions against, a Workflow transition's or a StateRules override's.
It asks the router's `permissionMatcher` about each permission the API's
schema names, and carries a calling service and who the principal acts
for. A caller written out of `ctx.principal` by hand carries none of
that. Without `withBehaviorCaller`, an operation runs holding no
permissions.

`asSystem()` reads every row. Do not return what it read to a caller
without checking that they may see it.

## Working with UUIDs and raw SQL

An id in TypeScript is 22 characters of base62. Postgres holds a `UUID`,
and compares the hyphenated form. The repositories and declared queries
convert each way; SQL you send yourself does not, so convert it:

```ts
import { uuidFromDb, uuidToDb } from "@superschematic/http-runtime/postgres";
import { ticketTable } from "@acme/desk-db-types/orm";

const { rows } = await deps.orm.query(
  "SELECT * FROM ticket WHERE customer_id = $1 AND body %> $2",
  [uuidToDb(customerId), text],
  { decode: ticketTable },
);
```

- **`uuidToDb(id)`** takes either form and throws on text that is no
  UUID. `ctx.principal.subject` needs it too.
- **`{ decode }`** reads each row as the table's repository does, ids
  included. Without it, pass each id through `uuidFromDb`.
- **`deps.orm.query`** runs in the ORM's transaction and tenant.
  `deps.db.query` runs in neither.
- Raw SQL adds no audience and no soft-delete condition. For a table with
  `@audience`, add the ones `audienceConditions` gives, or declare the
  statement as an `@query`, whose `:audience(t)` does.

[`superschematic audit code`](/superschematic/reference/cli/#audit-code-services-root)
finds a raw query on a modeled table, and a caller written by hand.

## Answers

| To answer | Write |
| --- | --- |
| The operation's own status | `return ticket` |
| Another status, or a header | `return new OperationResult(ticket, 201, { Location: url })` |
| 400, 401, 403, 404, 409, 422 | `throw badRequest("...")`, `unauthorized()`, `forbidden()`, `notFound()`, `conflict("...")`, `unprocessableEntity("...")` |
| 429 | `throw tooManyRequests(30)`, or `@rateLimit` on the operation |
| A behavior's refusal, a missing row or a stale version, as a generated route does | `behaviorOperation(() => ...)` around the work |

Each comes from `@superschematic/http-runtime`, and is sent as
`application/problem+json`. Any other error answers 500, with its text
kept in the log.

A repository's errors are answered inside `behaviorOperation(() => ...)`:
`NotFoundError` and `ParentNotFoundError` are 404, and
`VersionConflictError` is 409. Outside it each is a 500. A taken unique key
is a 500 in either place, though a generated table operation answers it
409: catch it and `throw conflict("...")`.

A shape, a length or a range belongs in the schema
([`Validate`](/superschematic/guides/modeling-types/)), which the route,
the SDKs and the forms all check.
