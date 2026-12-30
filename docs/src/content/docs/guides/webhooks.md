---
title: Tell other systems of an event
description: Outgoing webhooks. A system registers a URL over REST and is sent a signed POST each time the event happens, with retries, a new secret when it wants one, and a log of what was sent.
sidebar:
  label: Webhooks
  order: 5.692
---

An issue is opened, and another system should hear of it: a chat, a build, a
customer's own service. That system registers a URL. From then on, each time
the event happens, it is sent a POST with the event's data, signed.

You declare which events may be told, and add one class. The build writes the
routes, the signing, the retries and the log of what was sent, in TypeScript,
Go and Rust
([#821](https://github.com/parable-work/superschematic/issues/821)).

This page is about requests your API sends. For a request a third party sends
to you, see [Webhooks in API routes](/superschematic/guides/api-routes/#webhooks).

## Declare it

The database needs an event, the log of events, the table of who is told, and
the queue of what is sent to them:

```ts
import { audience, event, key, mcpEvents, notifier, queue } from "@superschematic/db";

@audience<Issue>({ owner: "createdBy" })
@event<Issue>({ kind: "issue.opened", title: "title", raise: { on: ["insert"] } })
@event<Issue>({ kind: "issue.changed", title: "title", raise: { on: ["update"], fields: ["title", "status"] } })
export abstract class Issue { ... }

@mcpEvents("log")
export abstract class IssueEventLog {}

@mcpEvents("subscriptions", { endpoints: true })
export abstract class IssueEventSubscription {}

@queue({ retries: 8, backoff: "1m", maxBackoff: "1h" })
@mcpEvents("deliveries")
export abstract class IssueEventDelivery {}
```

The build fills the last three classes. `raise` queues the event in the
write's own transaction, so no handler sends anything
([Raise it at a change of its row](/superschematic/guides/notifications/#raise-it-at-a-change-of-its-row)).
The notifier takes each event to the log, so the database declares
[its four classes](/superschematic/guides/notifications/#declare-the-notifiers-tables)
too. Without them the check refuses the `@event`, in every language. The
notifier needs a channel adapter in every environment, even when the app tells
no person anything.

The database's config names the keys that seal the endpoints' secrets
([encrypted fields](/superschematic/guides/database-tables/#encrypted-fields)):

```ts
sql: { dialects: ["sqlite", "postgres"], encryption: { key: "IssuesApiConfig.ISSUES_FIELD_KEYS" } }
```

The API says which events another system may be told, and what each one holds.
`outputs.api.mcp` is on, since that keeps the log:

```ts
import { mcpEvent, mcpEvents, requirePermission, webhookEndpointOperations } from "@superschematic/api";

@mcpEvents(Issue)
export class IssueEvents {
  @requirePermission(["issues.read"])
  @mcpEvent({ name: "issue.changed", event: "issue.changed", description: "An issue's title or status changed.", modes: ["webhook"] })
  changed(status?: IssueStatus): IssueView {
    throw new Error("schema declaration only");
  }
}

@webhookEndpointOperations(IssueEventSubscription, { managePermission: "webhooks.manage" })
@requirePermission(["webhooks.use"])
export abstract class Webhooks {}
```

`modes` has to hold `"webhook"`. The method's result is the data that is sent,
and its argument is the filter an endpoint may give. The class `Webhooks` has
no members: the build adds the routes below. `managePermission` is optional.

[`examples/webhook-endpoints`](https://github.com/parable-work/superschematic/tree/main/examples/webhook-endpoints)
is the whole of it, with a receiver.

## Register a URL

| Operation | Route | Who |
| --- | --- | --- |
| `listWebhookEvents` | `GET /api/webhook-events` | any caller of the set |
| `createWebhookEndpoint` | `POST /api/webhook-endpoints` | any caller of the set |
| `listWebhookEndpoints` | `GET /api/webhook-endpoints` | the caller's own; with `all=true`, a manager |
| `getWebhookEndpoint` | `GET /api/webhook-endpoints/{endpointId}` | owner, manager |
| `updateWebhookEndpoint` | `PATCH /api/webhook-endpoints/{endpointId}` | owner |
| `deleteWebhookEndpoint` | `DELETE /api/webhook-endpoints/{endpointId}` | owner, manager |
| `rotateWebhookEndpointSecret` | `POST /api/webhook-endpoints/{endpointId}/rotate-secret` | owner |
| `enableWebhookEndpoint` | `POST /api/webhook-endpoints/{endpointId}/enable` | owner |
| `disableWebhookEndpoint` | `POST /api/webhook-endpoints/{endpointId}/disable` | owner, manager |
| `testWebhookEndpoint` | `POST /api/webhook-endpoints/{endpointId}/test` | owner |
| `listWebhookDeliveries` | `GET /api/webhook-endpoints/{endpointId}/deliveries` | owner, manager |
| `getWebhookDelivery` | `GET /api/webhook-endpoints/{endpointId}/deliveries/{deliveryId}` | owner, manager |
| `redeliverWebhookDelivery` | `POST /api/webhook-endpoints/{endpointId}/deliveries/{deliveryId}/redeliver` | owner |

They are in OpenAPI and in every SDK. They are no MCP tools: an MCP client
[subscribes](/superschematic/reference/mcp-tools/#webhook-subscriptions-and-deliveries)
over its own protocol.

```sh
curl https://issues.example.com/api/webhook-endpoints \
  -H "authorization: Bearer $API_KEY" -H "content-type: application/json" \
  -d '{"event":"issue.changed","url":"https://hooks.example.com/issues","filter":{"status":"closed"}}'
```

The answer holds the endpoint and its `secret`. Keep the secret: no other
request answers it. You may send one of your own, `whsec_` and padded base64,
or text of 16 characters or more.

An endpoint receives one event. For two events, register two endpoints; they
may have the same URL, and the same secret when you send it. `filter` keeps the
events whose data holds the values given, and `listWebhookEvents` says which
keys each event takes.

An endpoint does not end. It is sent what happens from its registration on,
until it is disabled or deleted.

### What an endpoint may hear

An endpoint belongs to the caller who registered it: a user, a party or an
agent. It is sent what its owner may read, checked as each event happens:

- the owner still holds the permissions the event's method names;
- the owner may read the row, by its
  [`@audience`](/superschematic/guides/api-routes/#per-record-access), teams
  and tenant;
- the filter matches.

So a private issue reaches its opener's endpoints and no others. An owner who
loses access keeps the endpoint, and it falls silent.

The owner is the person, not the key or the session they called with. Revoking
an API key does not stop the endpoints registered with it: disable them, or
delete them. An endpoint holds the permissions its caller had, a key's few for
one registered with that key, narrowed to what the person's roles give now. An
update and an enable record the caller's again. Without the built-in user model
there are no roles to ask, and the recorded permissions stand
([who a subscriber is now](/superschematic/reference/mcp-tools/#webhook-subscriptions-and-deliveries)).

## Which URLs it may name

A URL must be `https`, with no name or password in it, and must not lead to a
private, loopback, link-local or cloud metadata address. The URL is checked
when it is registered, and its addresses each time a delivery connects. An
unfit one is a `400` whose error on `url` says why, such as `private` or
`https_required`.

To send to a system in your own network, an environment allows it with
`MCP_WEBHOOK_ALLOW_HOSTS`, `MCP_WEBHOOK_ALLOW_CIDRS` and
`MCP_WEBHOOK_ALLOW_HTTP`
([Webhook targets](/superschematic/reference/mcp-tools/#webhook-targets)). In a
stack, declare the ones you set on the API's `@envVars` class, as
`Nullable<string>`, and give their values in the environment's `env`.

## What is sent

```http
POST /issues HTTP/1.1
content-type: application/json
webhook-id: <the event's id>
webhook-timestamp: 1798578000
webhook-signature: v1,<signature>

{
  "subscriptionId": "<the endpoint's id>",
  "eventId": "<the event's id>",
  "name": "issue.changed",
  "timestamp": "2026-12-29T17:00:00.000Z",
  "cursor": "<its place in the log>",
  "data": { "id": "7D6emECuhFXsJnYbGRHDeE", "title": "The door sticks", "status": "closed" }
}
```

`data` is the event's view and nothing else of the row, with the value of any
`Secret` or `Encrypted` field cleared.

The row is read when the notifier takes the event to the log, a moment after
the write. So two quick changes may both send the later state, and a row
deleted in that moment sends nothing. From then on the data is fixed: a
delivery tried later, or sent again, holds the same.

An event's id is an opaque string. It is the same in the `webhook-id` header,
in the body's `eventId` and in the delivery log, and the same each time the
event is sent. Compare it whole, and read nothing from its form.

## Receive it

A receiver does three things, in this order:

1. **Check the signature**, over the body's bytes as they came, before parsing.
2. **Skip an event it has seen.** A delivery may arrive twice: an answer can be
   lost on its way back. Keep each `webhook-id`, in the transaction that acts
   on the event.
3. **Answer 2xx soon.** A delivery waits 10 seconds for its answer. Queue
   anything slow.

The signature follows [Standard Webhooks](https://www.standardwebhooks.com),
which has libraries in many languages. By hand, it is the HMAC-SHA256 of
`<webhook-id>.<webhook-timestamp>.<body>`, with the secret's base64 after
`whsec_` as the key, or the bytes of the text itself for a secret without that
prefix. The header holds one or more `v1,<base64>` signatures, with a space
between two, and any one that matches is enough. Refuse a timestamp more than
five minutes from now.

A receiver built on a runtime calls its function:

| | Verify a delivery |
| --- | --- |
| TypeScript | `verifyStandardWebhook(secret, headers, body)` from `@superschematic/http-runtime/mcp` |
| Go | `mcp.VerifyStandardWebhook(secret, headers, body, now, tolerance)` |
| Rust | `verify_standard_webhook(secret, headers, body, now, tolerance)` in the runtime's `mcp` module |

In all three, `headers` is a map whose names are in lower case. In Go and Rust,
`now` is in Unix seconds, and a tolerance of 0 means five minutes. TypeScript
takes the clock and five minutes when you give neither.

`scripts/other-system.ts` of the example is a receiver that uses neither.

### Order

No order is promised, for one row or at all. Deliveries run at once, and one
that failed arrives after later ones. When order matters, treat a delivery as
word that something changed, and read the row from the API. The body's
`timestamp` says when the event happened, and stays what it was when the event
is sent again, so a receiver can also tell an older delivery from a newer.

## When it fails

| The receiver answers | What happens |
| --- | --- |
| 2xx | delivered |
| 408, 429, 5xx, or nothing | tried again after the queue's `backoff`, then twice that, until its `retries` are spent; then dead |
| anything else, a redirect too | dead at once |

`@queue`'s [`retries`, `backoff` and `maxBackoff`](/superschematic/guides/queues/)
set how long that lasts. With those above, a delivery is tried nine times over
about three hours.

Three dead deliveries since the last one that was delivered disable the
endpoint, with `failures` as its `disabledReason`. `enableWebhookEndpoint`
starts it again. It is sent what happens from then on, and nothing of what
happened while it was disabled. A delivery that was waiting when its endpoint
was disabled is not sent: it is dead, and its `lastError` says so.

## Look at what was sent

`listWebhookDeliveries` answers an endpoint's deliveries, newest first, each
with its `state` (`waiting`, `sending`, `delivered` or `dead`), `attempts` and
`lastError`. `state=dead` keeps the ones that need attention.
`getWebhookDelivery` adds the body it sent. A delivered one stays for the
queue's `retain`, a week unless set. `lastError` never holds the path or the
query of the URL, since either may hold a token.

An endpoint's `updatedAt` is when the endpoint itself last changed. Disabling
it for its failures moves it, and a delivery or a test does not.

`redeliverWebhookDelivery` sends one again, with the body and the id it had. A
dead one is tried again at once. A delivered one is sent as a new delivery,
which a receiver that skips repeats does nothing with. One that still waits, or
is being sent, is refused with `409`.

`testWebhookEndpoint` sends an event named `webhook.test` with empty `data`. A
test that fails never counts toward disabling the endpoint.

## Change the secret

`rotateWebhookEndpointSecret` answers a new secret. For `overlapSeconds`
afterwards, a day unless given and a week at most, each delivery carries two
signatures, of the new secret and of the old. So the receiver may change over at
any time within it:

1. Rotate, and keep the new secret.
2. Give it to the receiver.
3. After the endpoint's `previousSecretUntil`, the old one signs nothing.

If the old secret has leaked, send `"overlapSeconds": 0`, and it stops at once.
A second rotation within the overlap drops the oldest secret, so no more than
two ever sign.

## Who may do what

The set's `@requirePermission` holds every route. With none, any signed-in
caller may use it. `@publicRoute` is refused, because an endpoint has to belong
to someone.

An endpoint is its owner's. A caller who holds `managePermission` stops one and
does not use it: they list everyone's with `all=true`, read one and its log,
disable it and delete it. They see its URL's origin, not its path, and no body
of a delivery. Anyone else is told, with `404`, that there is no such endpoint.

On a [tenant-scoped database](/superschematic/guides/multi-tenancy/), an
endpoint is kept in the tenant it was registered in, and hears of that
tenant's events alone.

## Where it runs

The routes run wherever the API does: on Postgres and SQLite, and in a
Cloudflare Worker over D1 or Postgres. Who sends the deliveries depends on the
language:

| | Who sends |
| --- | --- |
| TypeScript | a `@worker` of the deliveries queue, which you declare: `@worker({ queue: IssueEventDelivery })`, with no code of its own |
| Go | the API's server, on every replica |
| Rust | the API's server, on every replica, unless the API declares a `@worker` of the queue |

A TypeScript API without that worker builds, and its deliveries stay `waiting`:
declare it. The notifier's queue has
[a worker too](/superschematic/guides/notifications/#what-the-generated-server-wires),
without which no event reaches the log.

A generated server wires all of this. A server you write yourself gives the
router the service:

| | The service | Where it goes |
| --- | --- | --- |
| TypeScript | `webhookEndpointService(db, { fieldKeys })` of the API package | `RouterOptions.webhookEndpoints` |
| Go | `MCPWebhookEndpoints` of the API package | `Config.WebhookEndpoints` |
| Rust | `wired.webhook_endpoints()` of the API crate | `RouterOptions.webhook_endpoints` |

The TypeScript worker does not run as a Cloudflare Worker, which cannot check
the address it connects to, and the build refuses it there. Run it on
`cloudflare.container-worker`. A container reaches Postgres through Hyperdrive
and does not reach D1, so an API over D1 keeps endpoints, answers for them, and
has nothing on Cloudflare that sends to them. Put a database whose events other
systems hear of on Postgres there.

## Add it to a running project

`endpoints: true` adds columns to the subscriptions' table, an index to it and
an index to the deliveries. The migration keeps every MCP client's
subscription, which goes on as before. On Postgres it has no hazard. On SQLite
the two indexes hold the write lock while they are built, as any index does.

An endpoint belongs to a caller, so the API has to know who calls. In Go, an
API that is neither public nor over a user model takes that from an
`AuthMiddleware` in its implementation package. A new scaffold has one. If
yours was written before you declared the set, add it.
