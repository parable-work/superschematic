---
title: Event sinks
description: Bind the events a table's behaviors emit to an operation of the schema or to a named host sink, as data on its @behaviorWorker, with no handler written for the schema; what a sink may name, who runs it, how a host sink is delivered, what the build generates and what loading refuses.
sidebar:
  order: 12
---

A table whose behaviors emit events keeps them in an event queue (D104):
Schedules' `run`, Pool's `recheck`, Recurrence's `opened`, `reminded`,
`due` and `missed`, Moderation's `reported`, `removed` and `restored`, and
Comments' `mentioned` and `replied` on a table whose config sets
`events`. A `@behaviorWorker` claims each event and hands it to a method
of the API's `Workers`, which the project writes
([API routes](/superschematic/guides/api-routes/#a-tables-schedules-and-their-events)).

An event sink takes an event without that method (#1096). It is an entry
of the worker's `sinks`, and it is data: the event it takes, one target,
and a mapping from the event to the target's parameters. A target is one
of two things:

- an operation of the schema, which the worker runs through the
  database's repositories in the transaction that completes the event;
- a host sink, a name the host registers a handler for, with a payload of
  a type the schema declares.

A schema with sinks holds no code for its events, so a host that runs no
code of a project's can still run them.

## A worked example

`Problem` implements Schedules
([A row's schedules](/superschematic/guides/database-tables/#a-rows-schedules)).
Each run of a wake-up emits `run`. The worker below reports each run
`told` through the operation `schedulesReportRun`, and then hands it to
the host sink `wake`.

```ts
// schedules-api
import { Generic, Identity } from "superscalar";
import { auth, behaviorOperations, behaviorWorker } from "@superschematic/api";
import { Problem } from "@acme/schedules-db";

@behaviorOperations(Problem)
@auth
export abstract class ProblemActions {}

// What the host sink wake is handed.
export abstract class ProblemWoke {
  problem: Identity.UUID;
  schedule: string;
  run: Generic.Int64;
  nextAt?: Generic.Int64;
  event: string;
}

@behaviorWorker(Problem, {
  permissions: ["problems.schedule"],
  sinks: [
    {
      use: "Schedules",
      kind: "run",
      operation: "ProblemActions.schedulesReportRun",
      map: { id: "event.key", name: "payload.name", run: "payload.run", attempt: "payload.attempt" },
      constants: { outcome: "told" }
    },
    {
      use: "Schedules",
      kind: "run",
      host: "wake",
      payload: ProblemWoke,
      map: { problem: "event.key", schedule: "payload.name", run: "payload.run", nextAt: "payload.nextAt", event: "event.id" }
    }
  ]
})
export abstract class ProblemWakeUps {}
```

The same in YAML. A data form names the payload's type by its name, where
TypeScript names the class:

```yaml
# schedules-api
imports:
  - package: "@acme/schedules-db"
    types: [Problem]
scalars:
  Generic.Int64: { name: Generic.Int64, languagePrimitive: number }
  Identity.UUID: { name: Identity.UUID, languagePrimitive: string }
types:
  # What the host sink wake is handed.
  ProblemWoke:
    name: ProblemWoke
    role: EmbeddedStruct
    fields:
      - { name: problem, typeRef: { name: Identity.UUID }, required: true }
      - { name: schedule, typeRef: { name: string }, required: true }
      - { name: run, typeRef: { name: Generic.Int64 }, required: true }
      - { name: nextAt, typeRef: { name: Generic.Int64 } }
      - { name: event, typeRef: { name: string }, required: true }
operationSets:
  - name: ProblemActions
    operations: []
    behaviorOperations: { type: Problem }
    auth: true
workers:
  - name: ProblemWakeUps
    behaviorWorker:
      type: Problem
      permissions: [problems.schedule]
      sinks:
        - use: Schedules
          kind: run
          operation: ProblemActions.schedulesReportRun
          map:
            id: event.key
            name: payload.name
            run: payload.run
            attempt: payload.attempt
          constants:
            outcome: told
        - use: Schedules
          kind: run
          host: wake
          payload: ProblemWoke
          map:
            problem: event.key
            schedule: payload.name
            run: payload.run
            nextAt: payload.nextAt
            event: event.id
```

JSON writes the same members under `workers[].behaviorWorker.sinks`.

## Where a sink is declared

Sinks are an option of `@behaviorWorker`, on the API. The worker is what
takes the table's events out of their queue, it already names who it runs
as, and the operations a sink may run are the API's. The table's behavior
keeps its config, which the behaviors' core reads, free of what one API
does with its events: two APIs over one database may take the same event
two ways.

## What a sink names

| Member | Holds |
| --- | --- |
| `use` | the use that emits the event: the behavior's name for a use the table implements (`Schedules`), the field's for a use on a field |
| `kind` | the event's kind in the behavior's declaration (`run`) |
| `operation` | an operation sink's target, as its set and its name joined by a dot (`ProblemActions.schedulesReportRun`) |
| `host` | a host sink's name: lower-case words joined by dots or hyphens (`wake`, `audit.problem-woke`) |
| `payload` | a host sink's payload type, a type the schema declares |
| `map` | each parameter of the target and its source in the event |
| `constants` | each parameter the schema gives a value: a string, a number or a boolean |

A sink has `operation` or `host`, not both. A parameter is in `map` or in
`constants`, not both.

A source is one of four strings, and nothing else:

| Source | Value | Type |
| --- | --- | --- |
| `event.key` | the key of the row the event is about; a UUID in its wire form | the table's key |
| `event.at` | when the command that emitted the event ran, in epoch milliseconds | `Generic.Int64` |
| `event.id` | the event's id, the same on every delivery of it | `string` |
| `payload.<field>` | one field of the kind's payload, by name | the field's |

There is no path into a field, no expression and no function. The
TypeScript reader evaluates a decorator's argument statically and takes
literals alone, so a function, a call or an operator is refused where it
is written, with its line and column; the authoring package's types
refuse it first. The data forms hold each source to a pattern in the
schema file's JSON Schema.

## Operation sinks

A sink may run an operation that a `@behaviorOperations` set serves and
that writes: `schedulesReportRun`, `statusTransition`, `poolReportRoom`.
The generated repositories run such an operation through the behaviors'
core with no method of the project's, and the core holds it to its
caller. The operation may be one of another table of the same database:
its key then comes from the payload.

Any other operation is refused when the schema loads:

- an operation the project's implementation runs is code, and a sink runs
  none;
- a `@tableOperation`'s handler runs a route's request, as the caller a
  row's rule and audit fields name, and a worker is no such caller;
- an operation that reads writes nothing.

The mapping sets the operation's parameters: its key, by the name of its
path parameter (`id`), and the members of its input. Every required one
is set. A source's type fits its parameter's as a `@source` view's field
fits its source's: the same type, list for list. An enum's value also
fits a `string`. A payload field the event may leave out feeds no
required parameter, and an optional parameter whose field is absent is
left out of the call. A constant is held to its parameter's type, and to
an enum's values.

### Who runs it

The worker runs the operation as itself. There is no request and no
signed-in caller, so the caller is the worker: the subject
`<API>/<class>` (`schedules-api/ProblemWakeUps`), holding the permissions
`@behaviorWorker` lists and no others. It is the caller the worker runs
its deadlines and changes as. Nothing is skipped for it:

- A route that requires a permission (`@requirePermission` on the set)
  is refused at load unless the worker lists one that covers it. So is a
  route that admits only a calling service, or requires ownership.
- The permissions a behavior's own config names (Schedules'
  `permission`, a Workflow transition's) are the core's to check as the
  operation runs. A worker that does not list one loads with a warning,
  and the core then refuses it.
- The core's guards hold. A Workflow transition `by` a field of the row
  is refused unless the worker lists the config's `overridePermission`:
  the worker is no user a row names. A sink presents no preconditions
  (D104), so a write a use holds to one, a Lease's token, is refused.
- On a tenant-scoped table the event's message carries its row's tenant,
  and the worker binds the repositories to it for the whole transaction
  (#923), as a queue worker restores a claimed message's.

A refusal at run time fails the event, as a handler's error does: the
queue retries it after its backoff and marks it dead once its retries
are spent. The worker acts as no user, so a row's `updatedBy` is left as
it was.

## Host sinks

A host sink hands the event to a handler the host registers under the
sink's name. Its payload is built from the event by the mapping: each
required field of the payload's type is set, each field named is one the
type has, and each value fits its field. One name has one payload type
across the API.

The host supplies an `EventSinkDispatcher`. The API's package types it by
the schema: `EventSinkPayloads` maps each sink's name to its payload's
type, and `eventSinkDispatcher` makes a dispatcher of one handler per
name.

```ts
import { eventSinkDispatcher } from "@superschematic/http-runtime/event-sinks";
import type { EventSinkPayloads, EventSinksConstructor } from "@acme/schedules-api-api";

export const createEventSinks: EventSinksConstructor = deps =>
  eventSinkDispatcher<EventSinkPayloads>({
    async wake(delivery) {
      // delivery.payload is a ProblemWoke; delivery.eventId tells a repeat.
      deps.logger.info("woke", { event: delivery.eventId, problem: delivery.payload.problem });
    },
  });
```

A handler is given the sink's name, `eventId`, the worker, the table, the
use and the kind, the row's `key`, `at`, the `attempt`, the tenant when
the event carries one, the `payload`, and a `signal` that aborts when the
worker stops and its grace is over.

### Delivery

A host sink is called inside the event's transaction, after the event's
operations ran, and before the transaction commits.

- The call is no part of the database's transaction. Delivery is at
  least once: when the commit fails after the handler returned, or the
  worker dies in between, the event is delivered again.
- `eventId` is the event's id in the table's event queue. It is the same
  on every delivery of the event, so a host that must act once keeps the
  ids it has taken, by sink.
- A handler that rejects fails the event. The transaction rolls back,
  the operations' writes with it, and the queue retries the event.
- A sink the host registered no handler for fails the event, naming the
  sink. So does a worker run with no dispatcher. The event is retried,
  and dead once its retries are spent, where an operator sees it.

## Order and atomicity

One event is one transaction. The worker spends its claim of the event's
message, runs the event's operation sinks in the order declared, then its
host sinks in the order declared, and commits. When anything throws, all
of it rolls back: no operation's write is kept without the event's
completion, and no completion without the writes.

An event may have several sinks. Two sinks that give one event the same
target, the same operation or the same host sink, are refused: the event
would reach it twice.

## Beside Workers

A schema may bind sinks to some events and leave the rest to the
implementation. An event with a sink is no method of the API's `Workers`:
the build leaves the method out, so no event has both, and a `Workers`
that still declares the method does not type-check where it is written.
An event without a sink is handed to its method as before. An API whose
every event has a sink declares no `Workers`, and one whose sinks are all
operations needs nothing of the project's: its worker's entrypoint builds
no `Deps` and imports no implementation.

An event the database's notifier takes, Comments' and Recurrence's on a
database that declares one (D153), has its way out of the queue already. A
sink of it is refused.

## What the build generates

An API that declares a sink gets `event-sinks.ts` in its TypeScript
package. An API that declares none generates as before.

| Export | Holds |
| --- | --- |
| `<worker>EventSinks` | the worker's descriptors, as data: its table, the caller it runs operations as, and per event its sinks in the order they run, each value by name |
| `EventSinkPayloads` | the payload type of each host sink, by name |
| `EventSinks` | the dispatcher the host supplies, `EventSinkDispatcher<EventSinkPayloads>` |

The worker's queues function takes the dispatcher when a sink names a
host: `problemWakeUpsQueues(pool, orm, sinks)`. A stack's worker
entrypoint builds it with the implementation's `createEventSinks`, whose
type is the package's `EventSinksConstructor`; the scaffold stubs it, and
the build refuses an implementation that exports none.

A host that writes its own worker needs the descriptors and the
repositories, and no file of the schema's:

```ts
import { postgresQueue } from "@superschematic/http-runtime/postgres";
import { eventSinkQueue } from "@superschematic/http-runtime/event-sinks";
import { runWorkers } from "@superschematic/http-runtime/worker";
import { createOrm } from "@acme/schedules-db-types/orm";
import { problemEventQueue } from "@acme/schedules-db-types/queues";
import { problemWakeUpsEventSinks } from "@acme/schedules-api-api";

const orm = createOrm(pool);
const events = eventSinkQueue(postgresQueue(pool, problemEventQueue), orm, problemWakeUpsEventSinks, { dispatcher });
await runWorkers([events], { signal, concurrency: 1 });
```

`eventSinkQueue` handles each claimed event with `runEventSinks`, which
opens the transaction, spends the claim and calls `dispatchEventSinks`.
The three are exported for a host that composes them itself.

## Go and Rust workers

Sinks run in a TypeScript worker. The loader and the verification pass
are the same for every language, and the Go and Rust API packages
generate as before: they read no sink, and their `Workers` keeps a method
for every event. A stack that runs a behavior worker with sinks as a Go
or a Rust worker is refused when it is built, since the operations and
host sinks the schema names would not run.

## What loading refuses

Each refusal names the worker, the sink by its place in `sinks`, and its
use and kind: `ProblemWakeUps: @behaviorWorker(Problem) sinks[0]
(Schedules.run)`. One the TypeScript reader makes carries the file, line
and column; one the data forms' JSON Schema makes carries the file and
the member's JSON pointer.

| A sink that | Is refused because |
| --- | --- |
| is on a worker whose table emits no events | a sink takes an event of the table's event queue |
| names a use that emits none, or a kind the use does not emit | the refusal lists the events the table emits |
| names an operation set or an operation the schema does not declare | the refusal lists the sets, or the operations a sink may run |
| names an operation of another schema, by its service or by a set the schema imports | a sink runs an operation of its own schema |
| names an operation the implementation runs, a `@tableOperation`, or one that reads | see [Operation sinks](#operation-sinks) |
| names a route the worker's permissions do not cover | see [Who runs it](#who-runs-it) |
| leaves a required parameter or payload field unset | every required one is set |
| sets a parameter or field the target does not have | the refusal lists what it has |
| maps from a payload field the kind's payload does not have | the refusal lists the payload's fields |
| maps an optional payload field to a required parameter | the event may leave it out |
| maps a value of another type, or sets a constant of another type | the types do not fit |
| has both `operation` and `host`, or neither | a sink has one target |
| repeats another sink's target for the same event | the event would reach it twice |
| hands a host sink a type the schema does not declare, or a second type under one name | a host registers one handler for a name |
| holds a source that is not one of the four, an object, or a function | a sink is data |
