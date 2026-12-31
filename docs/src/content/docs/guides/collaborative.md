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
| `string` and string scalars (`Markdown`, `Name`, etc.) | `LoroText` | Plain text, for a text box or a code editor (`loro-codemirror`). For headings, lists and links, use a [`RichText`](/superschematic/guides/rich-text/) field |
| `@jsonField` structs, maps (`Record<K, V>`), `Generic.JSON` | `LoroMap` | Nested objects and arrays become nested Loro containers |
| Lists (`T[]`) | `LoroMovableList` | Supports concurrent inserts, deletes, and index moves |
| `RichText` | `LoroTree` | One node per block, with its text and marks. See [Documents](#documents) |

The schema verifier refuses fields that cannot be collaboratively merged: `@key` columns, relations and relation FK columns, `@stateMachine` columns, `@fenced` counters, behavior-owned columns, `Constants` fields, `Secret<T>`, and `Encrypted<T>`.

It also refuses a field whose pattern the rules core cannot run, and names the pattern. The pattern may be the field's scalar's, its `Validate` one, or one in a `@jsonField`'s fields. The core checks a merged draft with its own matcher, which runs a subset of ECMAScript patterns:

- `^` and `$`, `.`, and literal characters.
- Classes with ranges, such as `[A-Za-z0-9_-]` and `[^\x00\r\n]`.
- Groups with alternatives, such as `(a|b)` and `(?:a|b)`.
- The quantifiers `?`, `*`, `+`, `{n}`, `{n,}` and `{m,n}`.
- The escapes `\d`, `\w`, `\s`, `\D`, `\W` and `\S` (`\s` is ECMAScript's white space), `\t`, `\n`, `\v`, `\f`, `\r`, `\0`, `\xHH` and `\uHHHH`, and an escaped mark such as `\.`, inside a class and outside one.

Lookarounds, backreferences, word boundaries (`\b`), Unicode properties (`\p{L}`), lazy quantifiers, and any other escaped letter are outside the subset. Every built-in scalar's pattern is inside it, `Text.Markdown`'s `^[\s\S]*$` among them.

## Documents

A [`RichText`](/superschematic/guides/rich-text/) field holds a document: headings, lists, tables, callouts, images and your own blocks (#1348). List it in `fields` like any other, and its draft is a tree with one node per block. Two people who change different blocks, or different words of one block, both keep their changes. A person can type in a block while another moves it, wraps it or turns it into a heading.

Each block has an id, `attrs.id` in the document's JSON. The id stays when the block moves, changes type, or is written again by an API call. Comments and agents name blocks by it.

### Edit a document from the API

An agent or a script does not need Loro. Five operations read and change the document:

| Operation | What it does |
| --- | --- |
| `readDocument` | Reads the draft's document, with the ids of its blocks, as JSON or as Markdown |
| `editDocument` | Makes a list of edits, all or none |
| `annotate` | Marks a phrase as what a comment thread is about |
| `removeAnnotation` | Takes a thread's marks away |
| `repointLinks` | Names one row where the documents name another, in every `RichText` field of `fields`. `mergeInto` runs it ([Merging rows](/superschematic/guides/database-tables/#a-merge-and-the-documents-that-name-the-row)) |

```ts
const { markdown, draftSeq } = await sdk.pages.collaborative.readDocument(pageId, {
  field: 'body',
  format: 'markdown',
  ids: true,
});

await sdk.pages.collaborative.editDocument(pageId, {
  field: 'body',
  format: 'markdown',
  edits: [
    { replaceText: 'Monday', with: 'Friday' },
    { replaceSection: 'Risks', with: '- The date\n- The cost' },
    { insert: '## Next steps', at: 'end' },
  ],
});
```

Each edit is one of these:

| Edit | Effect |
| --- | --- |
| `{ insert, before }`, `{ insert, after }`, `{ insert, into }` | Adds blocks beside a block, or last inside one |
| `{ insert, at: 'start' }`, `{ insert, at: 'end' }` | Adds blocks at an end of the document |
| `{ replace, with }` | Puts blocks in the place of a block |
| `{ replaceSection, with }` | Replaces what is under a heading, named by its words or its id |
| `{ replaceText, with, in? }` | Replaces a piece of text that stands in one place alone |
| `{ delete }` | Deletes a block |
| `{ move, before }`, and the other places | Moves a block |
| `{ setDocument }` | Makes the document this one. Blocks that stay the same keep their ids |

A field with no document, or an empty one, is empty Markdown. A Go server leaves `markdown` out of that answer, as it does any optional text that is empty, so read an absent `markdown` as `""`.

An edit merges into the draft as another person's edit does, and open editors show it at once. It commits by the same rules as `applyUpdate`. If its content breaks the document's rules, the operation refuses with `invalid_content` and says where. A block id that is gone is `block_not_found`. Words that are not there are `text_not_found`, and words in several places are `text_not_unique`. An edit a table cannot take is `breaks_table` ([Tables and columns](#tables-and-columns)). Pass `expectedSeq`, the `draftSeq` you read, to refuse when anybody edited since.

`annotate` takes the two ends of the phrase and the words between them. An offset counts Unicode code points of the block's text, and a line break or a mention counts as one. In `quote`, a line break is a new line and a mention is nothing. Each text block in the range has a line of its own, and an empty block has an empty line. If the words at that place are different now, the operation refuses with `quote_changed`. `annotate` and `removeAnnotation` need the `comment` level of a table whose `@audience` has [levels](/superschematic/guides/api-routes/#read-comment-edit), and `editDocument` needs `edit`. A mark made while the draft has uncommitted edits stays in the draft with them, so a commenter never commits what an editor holds back.

On a table marked `@mentions`, the answer of `applyUpdate` and `editDocument` has `mentionsUnread`: the ids of the people the edit mentions who may not read the row. It is absent when the edit mentions nobody new ([Tell the people a page mentions](/superschematic/guides/sharing/#tell-the-people-a-page-mentions)).

### Tables and columns

In Markdown a table is a GFM table (#1348), and its first row is a row of headers:

```md
| Item | Price |
| --- | ---: |
| Tea | 3 |
| A \| B | first line<br>second line |
```

A `|` in a cell is `\|`, in code too, and a line break is `<br>`. A short row gets empty cells. A cell holds text and no blocks, so a list or a heading in one is its plain signs, and an image becomes a link.

A table with no header row, with a header column or with widths has a tag around its lines. The first line in the tag is the first row, whether that is a header or not. `readDocument` with `ids: true` writes the ids of the columns and the rows in the tag as well:

```md
<table headerRow={false} headerColumn={true} widths={[120,null]} columns={["1@7","2@7"]} rows={["3@7","6@7"]}>
| Tea | 3 |
| --- | ---: |
| Milk | 2 |
</table>
```

The id of a cell is in the JSON alone. Blocks side by side are tags too:

```md
<columns>
<column width={30}>
Left
</column>

<column>
Right
</column>
</columns>
```

A table's rows, columns and cells have ids as blocks do. `editDocument` takes them so:

| Edit | Effect |
| --- | --- |
| `{ insert, before }` or `{ insert, after }` a row, `{ insert, into }` a table | Adds rows. The content is one table, whose header row is a row as any other. In JSON it may be `tableRow`s. A short row gets empty cells |
| `{ insert, before }` or `{ insert, after }` a column | Adds columns. The content is one table with the new columns alone. Its first row goes to the first row. A row it does not have gets empty cells |
| `{ replace, with }` a row or a column | Puts rows in the place of a row, or columns in that of a column |
| `{ replace, with }` a cell | Sets the cell's text. Several paragraphs are its lines |
| `{ delete }` a row or a column | Deletes it with its cells. The last one takes the table along |
| `{ delete }` a cell | Empties the cell |
| `{ move, before }` or `{ move, after }` a row, `{ move, into }` a table | Moves a row, in its table or to one with as many columns |
| `{ move, before }` or `{ move, after }` a column | Moves a column in its table |

```ts
await sdk.pages.collaborative.editDocument(pageId, {
  field: 'body',
  format: 'markdown',
  edits: [{ insert: '| Milk | 2 |\n| --- | --- |', after: rowId }],
});
```

What would leave a table with cells missing or too many, or puts a block in a table or a row outside one, refuses with `breaks_table`: a row wider than the table, or columns with more rows than it has. `replaceText` and `annotate` work in a cell as in any text.

Two people may add rows and columns, move them and type in cells at once. If somebody deletes a row or a column while another person types in it, the row or the column stays with what they typed and nothing else.

`setDocument`, and an update of the row, find a table's parts again when the new document names no ids. A column is found by its cell in the first row, a row by what it says, and a cell by its row and its column. So an agent that writes a table back with a column more changes no cell that others type in.

### Write the field itself

You can also create or update the row with a document. The core checks it and refuses the write with `invalid_instance` if it breaks a rule. An update makes the smallest edit of the draft that gives the new document, so an open editor keeps its caret and blocks keep their ids. Open editors get it as a `draftUpdate` signal.

- An update sets the whole field. Uncommitted edits of that field that are not in the new value are undone. Edits of other documents of the row stay in the draft.
- A value without block ids leaves the row without them until the next commit. `readDocument` always has them.
- To empty a document, write `content: []`. A row's fields change by a merge patch, so leaving `content` out leaves the old blocks.

The row's text, list and map fields can be written the same way. Open editors get a `draftUpdate` for any write of a collaborative field, whether an update, a restored revision or another behavior's operation made it. The draft's text, lists and maps then say what the row says: one that differs is replaced whole, with its uncommitted edits, and one that does not stays as it is.

### Blocks that leave

A block that somebody deletes stays in the draft, hidden and empty. If another person was typing in it at that moment, their words show as a paragraph instead of being lost. In a table, they show in the row or the column they were typed in. When the history is cut (`shallowAfterCommits`), the server deletes up to 32 hidden blocks that had left before the cut before that one. Open editors get that as a `draftUpdate` signal with the same `seq` as the commit's own. Undoing the deletion after that makes a new block, with a new id.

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
| `.../read-document` | `POST` | Reads a `RichText` field's document as JSON or Markdown |
| `.../edit-document` | `POST` | Edits a `RichText` field's document by block id, heading or words |
| `.../annotate`, `.../remove-annotation` | `POST` | Adds or removes a comment thread's marks on a phrase |
| `.../repoint-links` | `POST` | Writes one row's key over another's in the `RichText` documents |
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
- **A history people use**: To let people name and restore versions, compose [`Revisions`](/superschematic/guides/database-tables/#naming-and-restoring-a-revision) on the same table with `fold`, and leave `history` off. Each commit then goes into the current revision until `quietMinutes` pass without one, and `editors` names who committed. `restoreRevision` edits the draft by the difference, so blocks keep their ids and open editors stay open.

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
- **Lost signals**: A session that misses a `draftUpdate` notices the gap at the next one, or at the stream's next frame, and reads what it lacks from the server. The stream does not have to reconnect. If the server no longer has the history the local document builds on, or that read finds a draft older than the local document, as after a restore, the session starts over from the server's document and calls `onReset` with the reason `stale_base`.
- **Offline queue**: Local binary updates queue in FIFO order while offline or experiencing transient 5xx failures and drain automatically with exponential backoff once connectivity returns.
- **Reset on refusal**: If the server refuses an update with `403`, `404`, `stale_base`, `invalid_update`, `update_too_large`, `document_too_large`, or `rate_limited` — or emits `draftDiscarded` — the session drops its rejected queue, fetches the authoritative snapshot from `readDraft`, recreates its local `LoroDoc`, and invokes `onReset` so editors rebind cleanly. What was typed meanwhile is kept unless it builds on a refused edit. If the read fails, the status stays `resetting`, and the session sends nothing and tries again until it has the snapshot.

## Compaction, shallow snapshots, and limits

- **`compactAfterUpdates`** (default `64`): Folds pending incremental updates in the `updates` sub-table into the single row snapshot so reads stay fast.
- **`shallowAfterCommits`** (default `100`): Periodically truncates the Loro DAG into a **shallow snapshot** to bound storage growth. Clients holding updates older than the shallow root, or built on edits the draft does not have, receive `409 stale_base`, causing `CollaborativeSession` to reset cleanly to the latest snapshot.
- **Size and rate limits**: `maxUpdateBytes` (default 256 KiB), `maxDocumentBytes` (default 1 MiB, measured on the compressed Loro snapshot), and `maxUpdatesPerMinute` (default `600` per editor per row) protect the database from oversized payloads and abuse.
