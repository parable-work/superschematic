---
title: Collaborative Editing
description: Composable Loro CRDT collaborative editing over named fields, validation-gated atomic commits, live draft and presence streaming, and offline-capable SDK sessions.
sidebar:
  order: 5.75
---

Composable collaborative editing (`#697`) lets multiple users edit named fields of a database table concurrently using [Loro](https://loro.dev/) CRDTs while keeping the committed SQL row valid at all times.

## Declare a collaborative table

Attach `implements Collaborative<Table, Config>` to any table in your database schema and list the fields that participate in the row's shared Loro document:

```ts
import { Generic, Identity, Temporal } from 'superscalar';
import {
  AutoGenerate,
  Collaborative,
  jsonField,
  key,
  versioned,
} from '@superschematic/db';

@jsonField
export class DocMeta {
  summary?: string;
  pinned?: boolean;
}

@versioned()
export abstract class Document
  implements
    Collaborative<
      Document,
      {
        fields: ['title', 'body', 'meta', 'tags'];
        autoCommit: true;
        history: { enabled: true; maxEntries: 100 };
        maxDocumentBytes: 1_048_576;
        maxUpdateBytes: 262_144;
        maxUpdatesPerMinute: 600;
        compactAfterUpdates: 64;
        shallowAfterCommits: 100;
      }
    >
{
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;
  body: string;
  meta: DocMeta;
  tags: string[];

  updatedBy?: Identity.UUID;
  updatedAt: Temporal.DateTime;
}
```

### Eligible fields and container mapping

Each named field maps deterministically to a Loro container inside the row's `LoroDoc`:

| Schema field shape | Loro container | Notes |
| --- | --- | --- |
| `string` and string scalars (`Markdown`, `Name`, etc.) | `LoroText` | Rich text / ProseMirror (`loro-prosemirror`) and CodeMirror (`loro-codemirror`) compatible |
| `@jsonField` structs, maps (`Record<K, V>`), `Generic.JSON` | `LoroMap` | Nested objects and arrays become nested Loro containers |
| `RichText` | `LoroTree` | One node per block of the [document](/superschematic/guides/rich-text/), its text a `LoroText` (#1348) |
| Lists (`T[]`) | `LoroMovableList` | Supports concurrent inserts, deletes, and index moves |

The schema verifier refuses fields that cannot be collaboratively merged: `@key` columns, relations and relation FK columns, `@stateMachine` columns, `@fenced` counters, behavior-owned columns, `Constants` fields, `Secret<T>`, and `Encrypted<T>`.

It also refuses a field whose pattern the rules core cannot run, and names the pattern. The pattern may be the field's scalar's, its `Validate` one, or one in a `@jsonField`'s fields. The core checks a merged draft with its own matcher, which runs a subset of ECMAScript patterns:

- `^` and `$`, `.`, and literal characters.
- Classes with ranges, such as `[A-Za-z0-9_-]` and `[^\x00\r\n]`.
- Groups with alternatives, such as `(a|b)` and `(?:a|b)`.
- The quantifiers `?`, `*`, `+`, `{n}`, `{n,}` and `{m,n}`.
- The escapes `\d`, `\w`, `\s`, `\D`, `\W` and `\S` (`\s` is ECMAScript's white space), `\t`, `\n`, `\v`, `\f`, `\r`, `\0`, `\xHH` and `\uHHHH`, and an escaped mark such as `\.`, inside a class and outside one.

Lookarounds, backreferences, word boundaries (`\b`), Unicode properties (`\p{L}`), lazy quantifiers, and any other escaped letter are outside the subset. Every built-in scalar's pattern is inside it, `Text.Markdown`'s `^[\s\S]*$` among them.

## Expose HTTP routes and live streams

Expose the table's behavior operations in your API schema with `@behaviorOperations`:

```ts
import { behaviorOperations } from '@superschematic/api';
import { Document } from '@schemas/my-db';

@behaviorOperations(Document)
export abstract class Documents {}
```

This generates the complete set of routes under `/api/documents/{id}/collaborative/...`:

| Route | Method | Purpose |
| --- | --- | --- |
| `.../apply-update` | `POST` | Merges a base64 binary Loro update into the row's draft, validates, and auto-commits when valid and `autoCommit` is enabled |
| `.../read-draft` | `POST` | Reads current merged values, `pendingReasons`, contributors, snapshot, and/or incremental updates after `sinceSeq` |
| `.../draft` | `GET` | `@subscribable` endpoint: returns the current draft snapshot on normal GET, or opens a live SSE / multiplexed WebSocket stream (`#696`) delivering snapshots and `event: signal` frames (`draftUpdate`, `draftCommitted`, `draftDiscarded`, `presence`) |
| `.../commit` | `POST` | Explicitly validates and commits a pending draft (optionally fenced by `expectedSeq`) |
| `.../discard-draft` | `POST` | Resets uncommitted draft edits back to the row's committed values and emits `draftDiscarded` |
| `.../list-history` | `GET`/`POST` | Paginates the truncated commit history sub-table when `history.enabled` is true |
| `.../send-presence` | `POST` | Validates and broadcasts an ephemeral `presence` signal (cursor, selection, or Loro `EphemeralStore` payload) without writing any database rows |

### Streaming committed signals to `SubscriptionHub`

A behavior's signals (`draftUpdate`, `draftCommitted`, `draftDiscarded`, `presence`) leave the repositories through `OrmOptions.onBehaviorSignals`, once the transaction that sent them commits. A rolled back transaction sends none. `behaviorSignalHook(hub)` publishes them to a `SubscriptionHub`, which sends each one to the SSE and multiplexed WebSocket streams open on its row as `event: signal`.

A generated server does this for you. When a database has a subscription hub, because an API on it serves a `@subscribable` read such as the draft's stream, and a table of it composes a behavior that sends signals, the server publishes them to that hub once the transaction that sent them commits. A TypeScript entrypoint opens that database's repositories with `onBehaviorSignals: behaviorSignalHook(hub)`. A Go entrypoint gives the database's ORM `OnBehaviorSignals` a hook that calls `subscribe.PublishBehaviorSignals(hub, ...)`. A Rust router hands its hub to the behavior operations (`Behaviors::publishing_to`), and each operation publishes its signals once it commits. A draft held open as a stream then gets `presence` when another editor calls `send-presence`, and `draftUpdate` and `draftCommitted` when an update commits. Each signal names its row by its table and its key as a change notice does, a UUID key hyphenated, and `presence`, `typing` and `viewing` are ephemeral: a stream gets them without running its read again.

What a generated server does not do yet:

- **Other processes.** Only the server's own repositories publish. A behavior worker, its drain on Workers, a job or a worker opens its repositories without a hub, so a signal sent there reaches no stream. No deadline sends a signal today, so this matters only when an implementation's worker or job calls an operation such as `applyUpdate`. The row's change notice still reaches the streams, which get the new draft as `event: data`. The server's Postgres listener already reads a signal carried in a change notice, but nothing sends one yet.
- **Replicas.** The hook publishes to the hub of the process that ran the write. When the API lists a memory store, the server attaches that same hub to the store (the API's `rateLimitStore`, or else the first store it lists), which carries each signal to the server's other replicas (#1201), so a stream another replica holds gets it too. With no memory store, or while the store is down, a stream on another replica is not sent the signal ([Share notices between replicas](/superschematic/guides/subscriptions/#share-notices-between-replicas)).
- **Workers.** A server on Cloudflare Workers has no subscription hub, so its repositories publish no signals.
- **Go transactions it did not begin.** The Go ORM holds a signal in the transaction that sent it. A transaction the ORM began, through `Transaction`, `TransactionWith` or an operation's own, reports its signals once it commits, and drops a rolled-back savepoint's. An operation run on a `pgx.Tx` or `*sql.Tx` you began yourself reports none.
- **Rust repositories.** A Rust server publishes the signals of the behavior operations its router serves. An implementation that runs an operation through the database's Rust repositories publishes nothing.

To wire the hook by hand, for repositories you open yourself:

```ts
import { behaviorSignalHook, createSubscriptionHub } from '@superschematic/http-runtime';
import { createOrm } from '@schemas/my-db';

const subscriptions = createSubscriptionHub();
const orm = createOrm(pool, {
  onBehaviorSignals: behaviorSignalHook(subscriptions),
});
```

## Validation gate, atomic commits, and `@versioned`

Every binary Loro update merges into the row's shared draft. After merging, the rules core materializes the named fields and validates them against:

1. **Field schemas and `Validate` rules** (length bounds, patterns, item limits, nested `@jsonField` shapes).
2. **Behavior guards** (`StateRules`, `Workflow`, `Freezes`, etc.) via `Cx::validate_update`.
3. **Database constraints** (`UNIQUE`, `FOREIGN KEY`, `CHECK`, `NOT NULL`) via savepoint fallback on commit.

When the merged draft is valid and `autoCommit` is `true` (the default), the merged fields are written to the table row in **one atomic transaction**. When any check fails — or when `autoCommit` is `false` — the merged CRDT draft stays intact in the row's sub-tables with structured `pendingReasons`, while the committed columns on the main row remain on their last valid state.

- **`updatedBy` and `lastEditor`**: `lastEditor` records the subject of the last editor in the batch; `contributors` tracks all editors who contributed to the commit; `updatedBy` is stamped on commit.
- **`@versioned` and optional `history`**: Uncommitted draft updates never modify the collaborative columns on the row. For a lightweight bounded log of collaborative commits (including `contributors` and `lastEditor`), enable `history: { enabled: true, maxEntries: 100 }`.

## TypeScript SDK client (`loro-crdt`)

Every generated TypeScript SDK whose API exposes a `Collaborative` table includes `collaborative.ts` (`createCollaborativeSession` and `bindCollaborativeRow`). Pass `() => new LoroDoc()` from `loro-crdt` so the SDK stays lightweight for non-collaborative apps:

```ts
import { LoroDoc } from 'loro-crdt';
import {
  bindCollaborativeRow,
  createCollaborativeSession,
} from '@schemas/my-api-sdk';

const session = createCollaborativeSession(
  bindCollaborativeRow(sdk.documents.collaborative, documentId),
  {
    createDoc: () => new LoroDoc(),
    onPresence: event => updateRemoteCursor(event),
    onReset: ({ reason, doc }) => rebindEditor(doc, reason),
  }
);

await session.connect();

// Local edits automatically flush via applyUpdate (and queue offline with backoff)
session.doc.getText('body').insert(0, 'Hello ');
session.doc.commit();

// Broadcast ephemeral cursor / selection state
await session.sendPresence({ selection: { from: 6, to: 6 } });

// Clean up on unmount
session.disconnect();
```

### Offline queue and reset on refusal

- **Local-echo deduplication**: Each session tags outbound updates with a `clientId` and ignores its own echoed `draftUpdate` signals.
- **Offline queue**: Local binary updates queue in FIFO order while offline or experiencing transient 5xx failures and drain automatically with exponential backoff once connectivity returns.
- **Reset on refusal**: If the server refuses an update with `403`, `404`, `stale_base`, `invalid_update`, `update_too_large`, `document_too_large`, or `rate_limited` — or emits `draftDiscarded` — the session drops its rejected queue, fetches the authoritative snapshot from `readDraft`, recreates its local `LoroDoc`, and invokes `onReset` so editors rebind cleanly.

## Compaction, shallow snapshots, and limits

- **`compactAfterUpdates`** (default `64`): Folds pending incremental updates in the `updates` sub-table into the single row snapshot so reads stay fast.
- **`shallowAfterCommits`** (default `100`): Periodically truncates the Loro DAG into a **shallow snapshot** to bound storage growth. Clients holding updates older than the shallow root receive `409 stale_base`, causing `CollaborativeSession` to reset cleanly to the latest snapshot.
- **Size and rate limits**: `maxUpdateBytes` (default 256 KiB), `maxDocumentBytes` (default 1 MiB, measured on the compressed Loro snapshot), and `maxUpdatesPerMinute` (default `600` per editor per row) protect the database from oversized payloads and abuse.
