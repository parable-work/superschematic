---
title: Events and notifications
description: Declare the events a table's rows raise, route them to people with rows, send each through the channels its recipient prefers, and take replies by text or email as the sender's own input.
sidebar:
  order: 5.69
---

A record changes, and someone should hear of it: an assigned ticket, a
duty missed, a file that went away. The notifier is the core's answer. A
table declares its events. Routes, stored as rows, say who hears of each.
Each recipient's preference rows say how. Channel adapters
([runtime providers](/superschematic/guides/runtime-providers/)) send, and a reply runs as the
person who sent it.

| Built | Not built yet |
| --- | --- |
| `@event` on a table; the notifier's tables and the channel identities, which the build fills, on Postgres, SQLite and D1 | Rust and Go on D1 |
| the same notifier in the Rust runtime, on Postgres and SQLite ([in Rust](#in-rust)), which a generated Rust server builds into its `Deps` on either, with its inbox, its relay callbacks and its worker (#707, #725) | |
| the same notifier in the Go runtime, on Postgres and SQLite, which a generated Go server builds into its `Deps` with its inbox, its relay callbacks and its worker, over Postgres or a database that lists `sqlite` first ([in Go](#in-go), #717) | |
| raising an event in the caller's transaction; Recurrence's opened, reminded, due and missed; a cleared reference; a table's Comments' mentions and replies ([conversations in the inbox](#a-tables-conversation-in-the-inbox)); a generated behavior worker that hands Comments' and Recurrence's events to the notifier itself (#713) | |
| routes as rows, by kind, table and filter, to relation paths, principals, roles and parties; a generated TypeScript, Go or Rust server that builds the notifier into its `Deps`, mounts the relays' callbacks and the inbox, and drains the dispatch queue ([the generated server](#what-the-generated-server-wires)) | |
| the recipient's audience held at routing and at send time; every adapter's health asked on a schedule by the dispatch queue's worker | |
| urgent, normal, digest and record; quiet hours, held to the instants they start and end on a night the clocks change (TypeScript, Go and Rust); digests and briefs | an inbox page in Topcoat |
| deliveries that fall through, time out and escalate | |
| replies by reference, trust per channel kind, echo and undo, and the audit | |
| a reply no keyword reads, interpreted by an agent run that acts for its sender, in TypeScript, Go and Rust ([below](#a-reply-an-agent-reads), #607) | |
| verifying an address by a code, and password reset by email; the dispatch queue drained on Workers over D1 | |
| a login that is an email address written as a `loginOwned` email identity, the routes that confirm it, and atomic login updates (`changeLogin` / `ChangeLogin` / `change_login`) that revoke the old login-owned identity, in TypeScript, Go and Rust ([below](#a-logins-email-address)) | |
| blind mobile push wake delivery (`deliveryMode: "wake"`, `@notifier("pushDevices")`, `sendWake(OutboundWake)`, `/api/notifications/devices` and `/api/notifications/inbox/since`, session-revocation hooks, and SDK methods) in TypeScript, Go and Rust (#932) | bundled APNs/FCM push gateway sidecar |

[D153](https://github.com/parable-work/superschematic/issues/602)
records the design and what is left. `examples/notifications` is the
worked example this page quotes. This page tells people. To tell another
system, which registers a URL, see [Webhooks](/superschematic/guides/webhooks/).

## Declare the events

`@event` on a table names a kind, the fields its payload carries, the
field a notice is titled by and its default urgency. A table repeats it
per kind.

```ts
@event<Ticket>({ kind: "ticket.assigned", payload: ["title", "status"], title: "title" })
@event<Ticket>({ kind: "ticket.overdue", title: "title", urgency: "urgent" })
@event<Ticket>({ kind: "ticket.summary", title: "title", urgency: "digest" })
export abstract class Ticket { ... }
```

Each recipient's notice carries the payload and shows the title, so the
build refuses a `Secret<T>` or `Encrypted<T>` field in either.

A behavior's events are kinds too: the use's member, a dot and the
behavior's kind. Recurrence emits `opened`, `reminded`, `due` and `missed` as it
moves an occurrence on, so `recurrence.missed` is a kind an `@event` may
make urgent:

```ts
@event<Duty>({ kind: "recurrence.missed", title: "title", urgency: "urgent" })
export abstract class Duty implements Recurrence<Duty, { ... }> { ... }
```

The four urgencies:

| Urgency | What happens |
| --- | --- |
| `urgent` | sent now, through quiet hours, and acknowledged; unacknowledged, it follows its route's escalation |
| `normal` | sent now, or when the recipient's quiet hours end |
| `digest` | batched into the recipient's next digest |
| `record` | a notice in the inbox, and nothing sent |

## Declare the notifier's tables

The notifier keeps its state in tables the database declares and the
build fills, one empty class per part, and the channel identities:

```ts
@notifier("inbox") export abstract class Notice {}
@notifier("deliveries") export abstract class Delivery {}
@notifier("routes") export abstract class NoticeRoute {}
@notifier("preferences") export abstract class NoticePreference {}
@notifier("subscriptions") export abstract class Subscription {}
@notifier("channelTrust") export abstract class ChannelTrust {}
@notifier("replies") export abstract class Reply {}
@notifier("pushDevices") export abstract class PushDevice {}
@queue() @notifier("dispatch") export abstract class NoticeWork {}
@channelIdentities() export abstract class ChannelIdentity {}
```

The inbox, the deliveries, the routes and the dispatch queue are
required. Where the first three are a tenant's, mark the dispatch queue
`@tenantScoped()` as well: a step that names no tenant finds no
route and fails (in Rust, on Postgres). The notifier runs on Postgres, SQLite and D1. A database that declares any of
this needs a channel adapter: the build refuses an environment that runs
an API over it with no channel slot set. The examples' adapters,
`examples/runtime-providers`' SMS and mail relays, send to stand-in
services in their tests; an app whose service takes another shape writes
its own adapter
([set up your own provider](/superschematic/guides/runtime-providers/#set-up-your-own-provider)).

## Raise an event

Raise an event in the transaction of the change that caused it:

```ts
await orm.transaction(async tx => {
  await tx.ticket.updateOne(id, { status: "overdue" });
  await notifier.raise(tx, { table: "Ticket", key: id, kind: "ticket.overdue" });
});
```

The event is a message of the dispatch queue: it commits with the change
or not at all, and its enqueue wakes the worker at once on Workers. A
generated behavior worker hands Comments' and Recurrence's events to the
notifier itself when the database declares it (#713); a behavior worker's
Workers method hands another behavior's event over with
`notifier.fromBehaviorEvent(tx, "Duty", "recurrence", event)`, and the
worker of a references table's `cleared` queue with
`notifier.cleared(tx, message)`.

`createNotifier({ onBehaviorEvent })` sees each behavior event first, in
TypeScript (#935). It is given the transaction, the table, the member,
the event, and `{ raise, agents }`: it may raise an event of its own,
request an agent run, answer `""` to drop the event, or answer
`undefined` to let the notifier raise `<member>.<kind>` as it would.

### Raise it at a change of its row

When an event is no more than "this field of the row changed", let the
`@event` say so with `raise`, and no code raises it:

```ts
@event<Issue>({
  kind: "issue.assigned", payload: ["title", "status"], title: "title",
  raise: { on: ["insert", "update"], fields: ["assignee"], when: [{ field: "assignee", notNull: true }] },
})
@event<Issue>({
  kind: "issue.statusChanged", payload: ["status"], title: "title", urgency: "record",
  raise: { on: ["update"], fields: ["status"] },
})
export abstract class Issue { ... }
```

`on`, `fields` and `when` mean what they mean on `@enqueueOnChange`: the
writes that raise it (`insert` and `update`), the fields whose change makes
an update raise it (every update when left out, once each, though on
SQLite an `@optimistic` or `@versioned` table's version bump is an update
of its own), and the conditions the row as written must meet. The build writes a trigger on the table, on
Postgres and SQLite, that puts a `raise` step (a new event id, the table,
the row's key and the kind) on the dispatch queue in the writer's
transaction, so a repository's write, a behavior's command and a script's
`UPDATE` each raise it. The worker reads the payload fields from the row as
it is when the step runs, then routes the event as a call of `raise` would,
with the step's id, so a step that runs again after a failure raises it
once. A `delete` is refused at `check`, since the worker would have no row
to read: raise that one in code before the delete.

The payload is the row a moment after the write, so two quick moves of a
status may raise two events that both carry the later status, and the
value the field held before is not in it.

Run the notifier on a worker of the dispatch queue:

```ts
@worker({ queue: NoticeWork, concurrency: 4 })
export abstract class Notify {}
```

whose handler is `message => notifier.handle(message)`.

## Route it

A route is a row: the event kind (or `*`), a table, a filter in the
repositories' filter syntax, its recipients, an urgency in place of the
event's, and an escalation.

```ts
await orm.asSystem().noticeRoute.createOne({
  name: "Overdue tickets page their people",
  eventKind: "ticket.overdue",
  filter: { status: { ne: "closed" } },
  recipients: [{ path: "owner" }, { path: "watchers" }, { role: "oncall" }],
  escalation: [{ afterSeconds: 600, channels: ["email"] }, { afterSeconds: 1800, recipients: [{ role: "leads" }] }],
});
```

| Recipient | Who |
| --- | --- |
| `{ path: "owner" }` | the principals a relation path of the record holds: a field of ids, through to-one relations (`project.owner`) |
| `{ principal: id }` | one user |
| `{ role: "oncall" }` | the users holding the role |
| `{ payload: "subjects" }` | the principals a member of the event's payload names, a string or a list: each a user, `role:<name>` the role's holders (a Comments event's subjects, #713) |
| `{ party: { table, key } }` | a party row, through its grants |
| `{ seat: "watcher" }` | the users seated in a seat of the record's `Seats`: each occupant, and the subject its `fromField` holds (#825) |
| `{ agent: name }` | an agent (D158): the route puts a run request about the record on the dispatcher's queue, in place of a notice ([agent runs](/superschematic/guides/agent-runs/)) |

Expose the route table through table operations behind a permission, so
editing routes is one.

Each recipient reads the record through its table's repository as
themselves: its audience and their grants hold. One who cannot read it
gets nothing, and nothing records that they were skipped. The notifier
asks again when it sends, so one who lost the record since hears nothing.

A table that keeps its watchers as a seat tells them through a `{ seat }`
recipient
([#825](https://github.com/parable-work/superschematic/issues/825)):

```ts
export abstract class Issue
  implements Seats<Issue, { seats: { watcher: { max: 200 }; lead: { fromField: "lead" } } }> { ... }

await sys.noticeRoute.createOne({
  name: "Status of what you watch",
  eventKind: "issue.statusChanged",
  subjectTable: "Issue",
  recipients: [{ seat: "watcher" }, { seat: "lead" }],
});
```

A subject watches with `takeSeat` and stops with `leaveSeat`. The notifier
reads the seat through Seats' own `listSeats`, as the system, when it
routes the event, so the subject a `fromField` holds is among them, and
one who left the seat is not. Each subject is a user, held to reading the
record as any recipient is. A subject that is no user's id is passed over
and logged, as is a seat the record's table does not have. A seeded
route's `{ seat }` must name a seat of its `subjectTable`, or of the one
table that declares its event kind; the build refuses any other.

## A table's conversation in the inbox

The in-app inbox is the notifier's (D153). A table's `Comments` whose
config sets `events` emits two events about the row, in the transaction
of the message that caused them
([#713](https://github.com/parable-work/superschematic/issues/713)):

```ts
// tickets-db
@audience<Ticket>({ owner: "owner" })
export abstract class Ticket implements Comments<Ticket, { events: true }> { ... }
```

| Event | When | Its `subjects` |
| --- | --- | --- |
| `mentioned` | a message comes to stand, or an edit adds mentions | the subjects it mentions, as written |
| `replied` | a reply comes to stand in a thread with followers | the thread's followers no mention reached |

Neither names the message's author or the subject it was written for
(`forSubject`). The payload carries the message, its thread, its author,
its `forSubject` and `via`, and the first 200 code points of its body.
The table's event queue holds them, so an API over the database declares
a `@behaviorWorker` of the table. Since the database declares the
notifier, the generated worker hands each to it as `comments.mentioned`
and `comments.replied` itself, in TypeScript, Go and Rust, and the API's
`Workers` has no method for either (#713). A Recurrence's events go to
the notifier the same way; another behavior's events go to the `Workers`
methods, which hand one on with `fromBehaviorEvent`.

A route of each kind reaches the subjects the event names, as any
route's recipients, each held to reading the row as themselves:

```ts
await sys.noticeRoute.createOne({ name: "Mentions", eventKind: "comments.mentioned", recipients: [{ payload: "subjects" }] });
await sys.noticeRoute.createOne({ name: "Replies", eventKind: "comments.replied", urgency: "digest", recipients: [{ payload: "subjects" }] });
```

So a mention on a row its subject cannot read reaches no one, and nothing
records it. Go's `notify.Notifier.FromBehaviorEvent` and Rust's
`Notifier::from_behavior_event` take the same events, and the routes'
`{ payload }` recipients reach the same principals.

A mention in a document is another event. A table marked `@mentions` raises
`<table>.mentioned`, such as `page.mentioned`, for each person a write adds to
those its documents mention. Its payload is `{ author, subjects }`. The
`@worker` of the declaration's queue is the runtime's, as the dispatch queue's
is ([Tell the people a page mentions](/superschematic/guides/sharing/#tell-the-people-a-page-mentions)).

## Send it

Each recipient gets a notice in the inbox, numbered among their own
(`#142`), and a delivery on the first channel their preferences name. A
preference row maps an event kind and an urgency (each or `*`) to channel
kinds in order, quiet hours, a time zone and a digest rule. A row with no
principal is the default. `quietStart` and `quietEnd` are
`Temporal.Time`, `timeZone` is a `Temporal.TimeZone` and `digest` is a
`Temporal.RecurrenceRule`, so a write that names no time of day, zone or
rule is refused.

The defaults are seed rows of the schema
([`@seedRows`](/superschematic/reference/migrations/#seeded-rows)), which
the migrations write and never overwrite: a person's own row, or an edit
an administrator makes to the default, stays. No unique constraint holds
the preference rows, so the seed names the fields that identify one:

```ts
@seedRows<NoticePreference>(
  [{ principal: null, eventKind: "*", urgency: "*", channels: ["sms", "email"],
     quietStart: "22:00", quietEnd: "07:00", timeZone: "Europe/Paris", digest: "FREQ=DAILY;BYHOUR=8;BYMINUTE=0" }],
  { key: ["principal", "eventKind", "urgency"] },
)
@notifier("preferences")
export abstract class NoticePreference {}
```

A person's own preference is a row the app writes:

```ts
await orm.asSystem().noticePreference.createOne({
  principal: ben, eventKind: "*", urgency: "normal", channels: ["email"], timeZone: "Europe/Paris",
});
```

Quiet hours start and end at instants in the recipient's zone (#602).
Each wall time is the first instant the clock shows it: on the night the
clocks go forward past it, the instant they jump; on the night they go
back over it, the first time it shows. So a window holds a notice for the
hours that pass: 22:00 to 07:00 in New York holds one 8 hours on the
night the clocks go forward and 10 on the night they go back.

A delivery is queued, then sent, delivered and read, or it ends failed or
acknowledged. A send that fails, or no delivery report in five minutes
from an adapter that reports them, falls through to the next channel. An
adapter whose health check fails is skipped, and the notifier raises
`channel.down`, which the routes send on the other channels. A delivery
that ended is kept 90 days, then `prune` deletes it; notices and replies
stay.

The dispatch queue's worker also runs digests and briefs. A subscription
row is a saved query, a recurrence rule (dated by the core's expansion)
from its `start`, a wall date-time (`Temporal.LocalDateTime`,
`2026-01-05T08:00:00`) read in its `timeZone`, a recipient and channels;
the query runs as its recipient.

## Take replies

A relay's `@webhook` route hands its request to the notifier, or an
inbound pipeline calls `reply` with the sender normalised. An app whose
senders include parties hands it to the inbound path instead, which gives
a user's reply to the notifier
([outside parties and inbound messages](/superschematic/guides/parties/)):

```ts
app.post("/webhooks/sms/inbound", async c =>
  c.json(await notifier.inbound("SMS", { headers: Object.fromEntries(c.req.raw.headers), body: await c.req.text() })));
```

The generated TypeScript server mounts that route for every channel slot
itself ([below](#what-the-generated-server-wires)).

A sender whose address is a verified channel identity runs as its
principal. A reply names its notice by number (`ACK 142`, `done 142`)
unless exactly one waits on its sender on that channel. `ack` acknowledges
and stops escalation. Any other verb is a reply action the app gives for
the event's kind:

```ts
const markDone: ReplyAction = {
  permission: "tickets.work",
  describe: "Marked done",
  async run(ctx) { ... return before; },
  async undo(ctx, before) { ... },
};
createNotifier({ orm, dispatch: noticeWorkQueue, providers, replies: { "ticket.overdue": { done: markDone } } });
```

It runs in a transaction as the sender, held to its permission, through
the same repository write the operation's route makes. The channel kind's
trust row caps what a reply may use: `{ channelKind: "sms", level: "low",
permissions: [] }` lets a text acknowledge and nothing else, since a
sender id can be spoofed. A kind with no row is low. An address entered by
hand acknowledges alone. The trust rows are seed rows too, keyed by the
unique channel kind:

```ts
@seedRows<ChannelTrust>([
  { channelKind: "sms", level: "low", permissions: [] },
  { channelKind: "email", level: "standard", permissions: null },
])
@notifier("channelTrust")
export abstract class ChannelTrust {}
```

Every reply is a row of the replies table: its
channel, its sender, what read the text (`keyword`), what it ran, and its
undo. Every action is echoed back with `UNDO 142`.

### A reply an agent reads

Keywords are the default. A notifier given an interpreter hands a reply
no keyword reads to an [agent run](/superschematic/guides/agent-runs/)
(#602, D158): one from a user's verified identity whose first word is not
`ack`, `undo` or a verb a reply action takes, about a notice of a record.
It may name the notice anywhere as `#142`, or by the one waiting.

```ts
const notifier = createNotifier({ orm, dispatch, providers, replies, agents: { request: (tx, input) => agents.notifierAgents.request(tx, input) }, interpret: { agent: "reader" } });
const agents = createAgents({ orm, requests, endpoint, providers, notifier, tools: { reply: notifier.replyTool } });
await agents.define(admin, { name: "reader", role: "reader-agent", tools: ["reply"] });
```

| Step | What happens |
| --- | --- |
| the reply | a row of the replies table at once, `interpreting`, its interpreter `agent:reader`; a run request in the same transaction, trigger `reply`, about the notice's record, acting for the sender, its task the text |
| the run | the agent's role narrowed to the sender's permissions; its token reaches the notice's record and what the role reaches from it, nothing more |
| the reply tool | runs one verb the notice takes, `ack` or a reply action, on that notice alone, held to the action's permission within the channel's trust as a keyword reply is; it names no notice, and a reply is acted on once |
| the echo | the action repeated back with `UNDO 142`, which undoes it as a keyword reply's undo does |
| a run that does not act | the reply ends `refused`, and the sender is told |

The run row's `input.reply` names the reply, and the reply's
`interpreter` names the agent, so the audit reads both ways.

Go and Rust hand a reply over the same way (#607). In Go the notifier's
`Options.InterpretAgent` names the agent, `Notifier.SetAgents` gives it
the dispatcher, and `agents.ReplyTool(notifier)` is the tool to put in the
dispatcher's `Options.Tools`. In Rust `Notifier::with_reply_interpreter`
names the agent and `notifier.reply_tool()` is the tool.

## Verify an address, reset a password

`notifier.addIdentity` adds an unverified address; `startVerification`
sends a six-digit code to it, and a reply with the code, or
`confirmIdentity`, verifies it. `passwordReset({ notifier, orm, identity })`
sends a reset code to the address the login names, through the email
adapter, and `complete` sets the new password with the identity service's
`resetPassword`, which ends every session, and verifies the address. Over
a service [without passwords](/superschematic/guides/users-and-sessions/#serve-sessions-without-passwords)
both are 403 and no code is sent.

### A login's email address

The notifier sends email to a `verified` or `entered` identity alone,
never to the user table's login. So where a login is an email address and
the database declares `@channelIdentities`, the identity runtime writes
the login as the user's email identity, `unverified`, when it creates the
user, and a sign-in writes it for a user who has none (#815).
`@channelIdentities` includes a `loginOwned` field (boolean, default
`false`) that marks these login-tracked rows so they stay distinct from
email addresses added separately by the app (such as through
`notifier.addIdentity`).

`@userSessions({ emailConfirmation: true })` serves
`POST auth/email/code`, which sends the code through the email adapter
with `startVerification`, and `POST auth/email/confirm`, which checks it
with `confirmIdentity`; then the notifier mails the address, with no code
of the app's. `emailConfirmation: "trusted"` writes the identity
`entered` instead.

Changing a user's login through `changeLogin` (TypeScript), `ChangeLogin`
(Go) or `change_login` (Rust) atomically updates the user's login,
revokes the old `loginOwned` email identity row (without affecting
app-added identities) and inserts a new `unverified` (or `entered` under
`emailConfirmation: "trusted"`) `loginOwned` row when no live email
identity already exists for the new address. If an app edits the user's
login column directly instead, the next sign-in revokes any stale
`loginOwned` rows and writes a row for the current login.
[Users and sessions](/superschematic/guides/users-and-sessions/#confirm-a-logins-email-address)
has the routes.

## What the generated server wires

A generated TypeScript server of an API over a database that declares the
notifier wires it itself (#702), in every entrypoint: `main.ts`,
`fetch.ts`, and each job's and worker's `main.ts` and `drain.ts`. Over a
database that lists `sqlite` first the pieces come from the runtime's
`./d1` entry, over a SQLite file under `stack dev` and a D1 binding on
Workers.

| Piece | What the server does |
| --- | --- |
| `deps.providers` | `providersOf(config)`, the API package's `providers.ts`: the slots of its `@providers` over the provider packages its config lists ([runtime providers](/superschematic/guides/runtime-providers/)) |
| `deps.notifier` | `createNotifier` over `deps.orm` and the dispatch queue, sending on every channel slot |
| relay callbacks | `POST /webhooks/<slot>/inbound` and `/webhooks/<slot>/status` per channel slot, the slot in lower case (`SMS` is `/webhooks/sms`) |
| the inbox | `GET /api/inbox`, `POST /api/inbox/<id>/read` and `/ack`, as the caller the API's authenticator establishes |
| a `@worker` of the dispatch queue | hands each message to `notifier.handle`; the implementation has no method for it |
| the worker's prune | `notifierUpkeepOf(deps)`: as it starts and every five minutes, and at each firing on Workers, it asks every adapter's `health` on its own (`notifier.checkHealth`), which raises `channel.down` for each that fails, at most every five minutes, and deletes the deliveries past their retention |

What only the app knows goes in `createRuntimeOptions`, which the
implementation may export; the server builds the notifier with what it
answers over what it fills:

```ts
import type { RuntimeOptionsConstructor } from "@acme/tickets-api-api";

export const createRuntimeOptions: RuntimeOptionsConstructor = deps => ({
  notifier: { replies: { "ticket.overdue": { done: markDone } }, defaultChannels: ["sms", "email"] },
  notifierRoutes: { inbox: "/api/me/notices" },
});
```

Password reset's routes stay the app's; a login's email confirmation is
the identity runtime's, over `deps.notifier`. The preferences' and the
channels' defaults are the schema's seed rows. Generated Go and Rust
servers also wire the notifier into `Deps` (`Deps.Notifier` in Go,
`Deps.notifier` in Rust) and pass it as the identity service's verifier
for email confirmation ([in Rust](#in-rust), [in Go](#in-go)).

## On SQLite and D1

A database that lists `sqlite` keeps the notifier's tables, its dispatch
queue and the channel identities as Postgres does (D189), and the
notifier runs over the `./orm/sqlite` entry's repositories. `createNotifier`
comes from the runtime's `./d1` entry, which a Worker bundles, as well as
from `./postgres`:

```ts
import { createNotifier } from "@superschematic/http-runtime/d1";
import { createOrm } from "@acme/tickets-db-types/orm/sqlite";
import { noticeWorkQueue } from "@acme/tickets-db-types/queues";

const notifier = createNotifier({ orm: createOrm(db), dispatch: noticeWorkQueue, providers });
await orm.transaction(tx => notifier.raise(tx, { table: "Ticket", key, kind: "ticket.overdue" }));
await runWorker(notifier.workerQueue(db), { signal });
```

| On SQLite and D1 | Why |
| --- | --- |
| `raise` writes the event as SQLite's statement of the dispatch queue in the ORM's transaction (`enqueue`, which writes the statement of the ORM's dialect) | on a file it commits with the change; D1 holds no transaction open, so there it is committed as it runs, as each of the transaction's statements is |
| `workerQueue(db)` takes a `SqlDatabase`, a pg pool or a queue's claims; over a `SqlDatabase` its claims are `sqliteQueue`'s, each in the connection's turn | a file is one connection, and a claim made while a handler's transaction is open on it would run inside it |
| a delivery after quiet hours, a timeout, an escalation and a digest are messages with a delay, due by the database's clock | the queue's `dueIn` statement on SQLite |
| the queue on SQLite has no slots and no next due time | a worker in drain mode over a SQLite file is not built (D145) |

On Cloudflare, a worker of the dispatch queue over D1 drains it at each
firing of its Cron Trigger through its D1 binding, and an enqueue due
before the next firing wakes its Workflow, as on Postgres through
Hyperdrive (D151, #702).

## In Rust

The Rust HTTP runtime's `orm::notify` is the same notifier, on Postgres
(D191) and on a SQLite file (#618). Each definition of a generated Rust
types crate carries each table's `@event` declarations and what each
table is to the notifier, so `Notifier::new` finds the inbox, the
deliveries, the routes and the rest by itself, and the crate re-exports
the module as `orm::postgres::notify`. It takes the database's tables,
Postgres's `orm::postgres::tables(pool)` or SQLite's
`orm::sqlite::tables(database)`, whose keys and behaviors a reply's
action writes through, and the dispatch queue's descriptor:

```rust
use superschematic_http_runtime::orm::notify::{approval_replies, Notifier, RaiseInput, ReplyInput};
use superschematic_http_runtime::queue::QueueDefinition;

let [(approve, approve_action), (deny, deny_action)] = approval_replies("Approval", "agents.approve");
let notifier = Notifier::new(orm::postgres::tables(pool.clone()), QueueDefinition::parse(queues::NOTICE_WORK_QUEUE)?)?
    .with_providers(deps.providers.clone())
    .with_reply("ticket.overdue", "done", Arc::new(MarkDone))
    .with_reply("approval.requested", approve, approve_action)
    .with_reply("approval.requested", deny, deny_action);

// In the transaction of the change that caused it: a Postgres client, a
// Store's transaction (`tx.db()`), or on SQLite the caller's own rusqlite
// transaction through `raise_sqlite(&connection, input)`.
notifier.raise(&tx, RaiseInput::of("Ticket", key, "ticket.overdue")).await?;
// The dispatch queue's worker.
run_worker(notifier.worker_queue(), move |message| { let n = notifier.clone(); async move { Ok(n.handle(message).await?) } }, options, shutdown).await?;
// A relay's @webhook route.
let outcomes = notifier.inbound("SMS", &request).await?;
```

A reply action is a `ReplyAction`: its permission, what its echo says, its
`run` and, when `undoable`, its `undo`. It runs on repositories of its
transaction that act as the sender, keep to what the sender reads and run
a behavior's command with the permissions the channel's trust leaves the
sender. `approval_replies` are the `approve` and `deny` of an approval a
route sends to the people who hold its permission: each decides the row
as the replier, refuses an agent run and an approval already decided, and
writes the state, who decided it and on which channel.

`from_behavior_event` takes a behavior worker's event from its Workers
method, `cleared` a cleared reference's message, and `PasswordReset` sends
a reset code through the email adapter and sets the password with the
identity service's `reset_password`. Rust has no ambient caller, so a
recipient's read of the record opens the repositories for the recipient
(`with_access`). The wall time of quiet hours and digests is read from
Postgres, which holds the zone database, and on SQLite from the IANA
database the runtime bundles. Quiet hours start and end at their
instants in the recipient's zone, as in TypeScript and Go, on a night the
clocks change too (#602). A route that names an agent puts
a run request on the agent dispatcher's queue in the routing transaction,
once `with_agents` gives the notifier that queue (D193); without it, the
route's agent is logged and reaches no one. `Notifier::routes` serves the
in-app inbox and the relays' routes, which hand a reply to `inbound` and a
delivery status to `statuses`.

A generated Rust server builds the notifier into its `Deps`, with the
dispatcher's approve and deny and its requests queue, mounts the inbox and
the relays' routes, and runs a `@worker` of the dispatch queue through
`handle` (#620); the implementation adds its reply actions in
`Wire::notifier` ([the generated Rust server's
wiring](/superschematic/guides/api-routes/#the-generated-rust-servers-wiring)). A party's address whose grants
have all ended since it was verified is sent nothing.

On SQLite (#618) the notifier runs the same statements of the
repositories in SQLite's words. Its transactions are held writes of the
file (`orm::sqlite::Database::begin_async`): every other task's write
waits for one, and the task's own reads and writes run in it, so a reply's
action that calls the dispatcher or the inbound path writes in the reply's
transaction. A reply action's statements answer at once there, and so
must a file's bucket the inbound path calls in a transaction.
`worker_queue()` claims the dispatch queue over a connection of its own to
the file; it takes no slot and reads no next due time (D145). A generated
Rust server over a database that lists `sqlite` first wires the notifier
over the file as it does over a pool (#725): its `Wired` builds it over
the file's tables, and its dispatch worker claims the queue there.

## In Go

The Go HTTP runtime's `notify` package is the same notifier, on Postgres
(D190). The generated Go ORM of a database that uses the notifier writes
`notifications.go`: the notifier's tables by part with their columns, each
table's key, events and to-one relations, and `Database.Notifications()`,
the host the notifier runs through. `notify.New` finds the inbox, the
deliveries, the routes and the rest from it:

```go
replies := map[string]map[string]notify.ReplyAction{
	"ticket.overdue":     {"done": markDone},
	"approval.requested": notify.ApprovalReplies("Approval", "agents.approve"),
}
notifier, err := notify.New(db.Notifications(), notify.Options{Providers: deps.Providers, Replies: replies})

// In the transaction of the change that caused it.
err = db.Transaction(ctx, func(tx orm.TxInterface) error {
	_, err := notifier.Raise(ctx, tx, notify.RaiseInput{Table: "Ticket", Key: key, Kind: "ticket.overdue"})
	return err
})
// The dispatch queue's worker.
err = worker.Run(ctx, notifier.WorkerQueue(), options)
// A relay's @webhook route.
outcomes, err := notifier.Inbound(ctx, "SMS", request)
```

A reply action is a `notify.ReplyAction`: its permission, what its echo
says, its `Run` and, when it can be undone, its `Undo`. It runs in a
transaction of the database, and its `ReplyContext` holds that transaction
(`Tx`, the ORM's `TxInterface`) and a context that acts as the sender
(`Ctx`): the repositories keep what it reads and writes to what the sender
sees, and a behavior's command runs with the permissions the channel's
trust leaves the sender. `ApprovalReplies` are the `approve` and `deny` of
an approval a route sends to the people who hold its permission: each
decides the row as the replier, refuses an agent run and an approval
already decided, and writes the state, who decided it and on which
channel.

A recipient reads the record through the record's repository as
themselves, held to its audience and their grants. A route's filter and a
brief's saved query are in the repositories' filter syntax, which the ORM
reads into the table's filter. `FromBehaviorEvent` takes a behavior's
event from the project's Workers method, `Cleared` a cleared reference's
message, and `notify.PasswordReset` sends a reset code through the email
adapter and sets the password with the identity service's
`ResetPassword`. The wall time of digests is read from Postgres, which
holds the zone database. Quiet hours start and end at their instants in
the recipient's zone (`QuietDelayAt`, #602), from Go's zone database,
which the runtime carries. Whether an adapter reports
statuses or reads inbound messages is whether it implements
`providers.ChannelStatusReader` and `providers.ChannelInboundReader`. A
route that names an agent puts a run request on the dispatcher's queue
when the notifier holds one (`Options.Agents`, D192); without it the
route is logged and reaches no one.

A stack's Go server builds the notifier into `Deps.Notifier` itself, with
the reply actions and the rest of the options its implementation's
`NewWiring` answers in `Wiring.Notifier`. It mounts the notifier's routes
(`Notifier.Routes`): the caller's inbox at `GET /api/inbox`, and
`POST /api/inbox/{id}/read` and `/ack`, behind the API's auth step, and
each channel slot's relay callbacks at `POST /webhooks/<slot>/inbound`
and `/status`, outside it, `/webhooks/sms` for slot `SMS`. A `@worker` of
the dispatch queue is the notifier's, and the implementation has no
method for it. [The generated Go server](/superschematic/guides/agent-runs/#the-generated-go-server)
lists the whole wiring.

On SQLite the Go runtime runs the same notifier (#618), as the TypeScript one
does (D189). `(*SQLiteDatabase).Notifications()` is its host over the SQLite file,
and the runtime writes its statements over its own tables in SQLite's
words: a parameter `?n`, a list read through `json_each`, a time as RFC
3339 text, each cell read back as the Postgres driver reads its column
([Go on SQLite](/superschematic/guides/database-tables/#go-on-sqlite)). Its
`Raise` enqueues in the caller's `*SQLiteTx`, so an event commits with
the change, and `WorkerQueue()` claims the dispatch queue on SQLite, which
has no slots and no next due time (D145). The wall time of digests is
read from Go's zone database there, which the runtime
carries. The generated server wires it over a database that lists
`sqlite` first as over Postgres (#717), its dispatch worker claiming the
queue on the file.

## Blind mobile push wake delivery

Mobile and browser push relays (APNs, FCM, Web Push) inspect or log push
payloads and can queue notifications on lock screens after a recipient's
access has been revoked. `@notifier` supports a **blind wake delivery mode**
(`deliveryMode: "wake"`, #932) so zero plaintext titles, bodies, table names,
event kinds, or encrypted fields ever leave the server over push:

1. Declare `@notifier("pushDevices")` on an empty table class in the database
   schema. The build fills `principal`, `platform` (`"apns" | "fcm" | "webpush"`),
   `deviceToken` (marked `Encrypted<string>` when `outputs.sql.encryption` is
   enabled), `deviceTokenHash`, `wakeCapabilityHash`, `keyAttestation`,
   `session`, `lastSeenAt`, `failedDeliveries`, `revokedAt`, `revokedReason`,
   and `createdAt`.
2. Implement a `channel` provider whose manifest lists `operations: ["sendWake", "health"]`
   and whose adapter sets `deliveryMode: "wake"` and `sendWake(wake: OutboundWake)`
   (or `ChannelWakeAdapter` in Go / `ChannelDeliveryMode::Wake` in Rust).
   `OutboundWake` structurally carries only `{ deviceHandle, platform, wakeId, priority, badge?, idempotencyKey? }`.
   Wake channels are one-way signals: they cannot implement `inbound` and are
   refused if listed as reply-capable channels in `ChannelTrust`.
3. When delivering to a wake channel:
   - Quiet hours hold `normal` wakes until the quiet window ends while
     `urgent` wakes deliver immediately.
   - If `sendWake` returns `tokenInvalid: true` (APNs `410 Unregistered` or
     FCM `UNREGISTERED`), the notifier durably revokes that `PushDevice` row
     (`revokedReason = "tokenInvalid"`). Consecutive failures past the cap
     (default 5) auto-revoke the device (`revokedReason = "failures"`).
   - If zero devices succeed, the delivery fails and automatically falls
     through to the recipient's next preference channel (such as SMS or email).
   - A wake delivery never counts as acknowledged: urgent escalations keep
     firing until the authenticated client explicitly acknowledges the notice.
4. Generated servers and SDKs (TypeScript, Go, Python, Rust) expose three
   authenticated endpoints when `@notifier("pushDevices")` is declared:
   - `POST /api/notifications/devices` (`registerPushDevice`): registers or
     rotates a device token (capped at 20 active devices per principal with
     LRU eviction; shared-device reassignment revokes the prior owner).
   - `DELETE /api/notifications/devices/{id}` (`revokePushDevice`): revokes a
     device on sign-out.
   - `GET /api/notifications/inbox/since` (`pullInboxSince`): cursor-paginated
     pull invoked by the woken client, re-checking `@audience`, `@team`, and
     `@accessGrants` visibility at read time so revoked access returns zero
     restricted notices.
5. `@userSessions` identity services automatically revoke bound `PushDevice`
   rows on logout, session revocation, password change/reset, and user disable.

Reference implementations live in `examples/runtime-providers`:
`push-wake-stub` (local in-memory wake sink) and `blind-push-gateway`
(`POST /v1/wake` HTTP client authenticated by a capability bearer token for
stateless APNs/FCM distributor gateways).
