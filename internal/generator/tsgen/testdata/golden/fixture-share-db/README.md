# fixture-share-db TypeScript Types

Auto-generated TypeScript types and validation helpers for the `fixture-share-db` schema.

## Overview

This module provides type-safe TypeScript interfaces and utilities for working with the fixture-share-db schema on the client side. It includes:

- **Type definitions** - TypeScript interfaces for all types, scalars, enums, and unions
- **Validation** - Client-side validation matching server-side constraints

## Installation

```bash
bun install
bun run build
```

## Usage

### Importing Types

```typescript
// Type-only import (zero runtime) - use for smallest bundle
import type { ContactEmail, CryptoSHA256, FileMediaType, FileSizeBytes, GenericFloat64, GenericInt64, GenericJSON, IdentityUUID, TemporalDateTime, TemporalLocalDateTime, TemporalRecurrenceRule, TemporalTime, TemporalTimeZone, TextMarkdown, Board, Delivery, Invitation, Member, Note, Notice, NoticeRoute, NoticeWork, OAuthClient, OAuthCode, OAuthGrant, OAuthToken, Page, PageCard, PageCommentsConversations, PageCommentsDeliveries, PageCommentsDrafts, PageCommentsEdits, PageCommentsFollows, PageCommentsMessages, PageCommentsReactions, PageCommentsReads, PageDeadline, PageMentionedPeople, PageMentions, PageRankEnds, PageReferences, Person, SearchIndex, SearchIndexing, Session, ShareLink, UserApiKey, UserCredential, Workspace,  } from '@schemas/fixture-share-db-types/types';

// Or from main entry (re-exports everything, including scalar validation)
import { ValidationErrors, ValidationResult } from '@schemas/fixture-share-db-types';
```

### Validation

All scalar types and complex types have validation functions. Use subpath imports for smaller bundles:

```typescript
// Granular import (~1KB) - recommended for tree-shaking
import { validateEmail, validateEmailRequired } from '@schemas/fixture-share-db-types/validators/scalars/email';

// Or import all validators (full bundle)
import { validateEmail } from '@schemas/fixture-share-db-types';

// Optional validation
const [valid, errors1] = validateEmail("user@example.com");

// Required validation
const [valid2, errors2] = validateEmailRequired(null);
```

### Validation Error Format

Validation errors follow a standardized format (see `validation_errors.md`):

```typescript
{
  "fieldName": [
    { "validator": "maxLength", "message": "must be less than 255 characters" }
  ],
  "fieldName2": [
    { "validator": "required", "message": "required field" }
  ],
  "nestedField": {
    "nestedFieldName": [
      { "validator": "pattern", "message": "invalid format" }
    ]
  }
}
```

## Generated Files

- `types/` - Pure TypeScript types (no runtime); use `@schemas/fixture-share-db-types/types` for zero-runtime imports
- `validators/` - Validation functions; use `@schemas/fixture-share-db-types/validators/scalars/<name>` for granular imports
- `mask/` - Secret-masking helpers for types with @secret fields
- `index.ts` - Main export (re-exports all; backward compatible)

## Type System


### Scalars (14)


- **Contact.Email** - An email address
  - TypeScript type: `string`
  - Max length: 255


- **Crypto.SHA256** - Lowercase hexadecimal SHA-256 digest
  - TypeScript type: `string`
  - Pattern: `^[0-9a-f]{64}$`
  - Min length: 64
  - Max length: 64


- **File.MediaType** - IANA media type (MIME type): type/subtype with optional parameters, normalized to lowercase (e.g., image/png, text/csv;charset=utf-8)
  - TypeScript type: `string`
  - Max length: 255


- **File.SizeBytes** - File size in bytes (non-negative, BIGINT-backed)
  - TypeScript type: `number`
  - Minimum: 0
  - Maximum: 9007199254740991


- **Generic.Float64** - A finite 64-bit floating-point number
  - TypeScript type: `number`


- **Generic.Int64** - Signed 64-bit integer; range bounded by JavaScript's safe-integer ceiling.
  - TypeScript type: `number`
  - Minimum: -9007199254740991
  - Maximum: 9007199254740991


- **Generic.JSON** - Any valid JSON value: object, array, primitive, or null
  - TypeScript type: `JSONValue`


- **Identity.UUID** - UUID v4 with automatic base62 encoding for client-facing APIs
  - TypeScript type: `string`
  - Pattern: `^([0-9A-Za-z]{1,22}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`


- **Temporal.DateTime** - ISO8601 datetime string. Epoch wire values keep this scalar and declare x-temporal-format (unix, unix_millis, unix_micros, unix_nanos) on the property; the unit is never guessed from digit count.
  - TypeScript type: `JSDate`
  - Wire format: TypeScript schemas use `@temporalFormat('...')`; JSON/YAML schemas use `x-temporal-format`.


- **Temporal.LocalDateTime** - Date and time of day with no zone or offset (a wall-clock reading), normalized to 'YYYY-MM-DDTHH:MM:SS'. Accepts 'T', 't' or a space between the date and the time, and a time without seconds. Refuses a value that carries a zone or an offset.
  - TypeScript type: `string`
  - Max length: 40


- **Temporal.RecurrenceRule** - RFC 5545 recurrence rule, without DTSTART
  - TypeScript type: `string`
  - Min length: 6
  - Max length: 512


- **Temporal.Time** - Time of day, normalized to 24-hour 'HH:MM:SS'. Accepts 24-hour 'HH:MM' or 'HH:MM:SS' (hours 00-23), or 12-hour 'H:MM'/'HH:MM' with optional ':SS' and a required AM/PM suffix in any case (hours 1-12), so '1:05pm' and '1:05 PM' are both '13:05:00'. Seconds and the space before AM/PM are optional.
  - TypeScript type: `string`
  - Pattern: `^(?:(?:[01][0-9]|2[0-3]):[0-5][0-9](?::[0-5][0-9])?|(?:0?[1-9]|1[0-2]):[0-5][0-9](?::[0-5][0-9])?\s?[AaPp][Mm])$`


- **Temporal.TimeZone** - IANA tz database name: UTC, GMT, or two or more '/'-separated segments of ASCII letters, digits, '_', '-', and '+', each starting with a letter (e.g., America/New_York, America/Port-au-Prince, Etc/GMT+5). Checks the name's shape, not that a tz release lists it.
  - TypeScript type: `string`
  - Pattern: `^(?:UTC|GMT|[A-Za-z][A-Za-z0-9_+-]*(?:/[A-Za-z][A-Za-z0-9_+-]*)+)$`
  - Max length: 100


- **Text.Markdown** - Markdown text
  - TypeScript type: `string`
  - Pattern: `^[\s\S]*$`







### Types (35)


- **Board** - A list that its owner may open to everyone, with no levels, no links and
no public rows: what a guest and a link meet beside the pages.

- **Delivery**

- **Invitation**

- **Member** - Who belongs to a tenant, a guest of it among them.

- **Note** - A note, which a link opens and an address may be invited to, and which is
never public: everyone is every signed-in caller who is no guest, and a
guest or a link sees the notes that name them.

- **Notice** - What the notifier keeps, which the build fills (D153).

- **NoticeRoute**

- **NoticeWork**

- **OAuthClient** - An OAuth client: a metadata document's, cached, or one that registered.

- **OAuthCode** - An OAuth authorization request: pending while its user consents, then the code its client redeems once.

- **OAuthGrant** - An OAuth grant: the user who gave it, the client that holds it, the permissions it narrows them to, and when it ends.

- **OAuthToken** - An OAuth access or refresh token: the grant that issued it, the SHA-256 of its text, and when it ends.

- **Page** - A page under another or at the top, whom its parent's readers see and its
own lists add to. It may be public, opened by a link, or shared with an
address that has no account yet, and it tells the people it mentions.

- **PageCard** - Another page, shown as a card.

- **PageCommentsConversations** - On a table, one row per row that has had a message, kept for the table as a whole: the greatest message id, reaction number and stand the row's conversation has given. Every write of a conversation moves its row's version, which holds two writes of one conversation apart; a delete of the row leaves it, so a row re-created with the key numbers on from it and never reuses an id.

- **PageCommentsDeliveries** - On a table, one row per message and subject that should hear of it, keyed by the message and the subject: each subject a message that comes to stand mentions and each follower of its thread but its author, and each subject an edit adds a mention of. A notifier or an agent dispatcher outside the core claims and settles them with claimDeliveries and settleDeliveries; the core sends nothing. The inbox reads its mentions from them. A delete or a purge of the message deletes them but the claimed ones, and so does a delete of the row.

- **PageCommentsDrafts** - On a table, one row per chunk a non-empty appendDraft added to a composing message's draft, keyed by the message and the chunk's offset: the draft is its chunks in offset order. A finish, an interrupt, a delete or a purge of the message deletes them, and so does a delete of the row.

- **PageCommentsEdits** - On a table, one row per edit of a message, keyed by the message and the edit's number: what the message held before the edit, who made it and when. A delete or a purge of the message deletes them, and so does a delete of the row.

- **PageCommentsFollows** - On a table, one row per subject and thread it has state on, keyed by the thread and the subject: whether it follows the thread, and its read marker on the thread's replies. A message that stands makes its author follow its thread, and its mentions too, but not a role:<name>; follow sets it, and markRead with a thread moves its marker. A purge of the thread, and a delete of the row, deletes them.

- **PageCommentsMessages** - On a table, one row per message of the row's conversation, keyed by its id: its thread and the message it quotes, its author, its state, its body, blocks and mentions, when it was posted and last edited, how many edits it has had, whether it is pinned, the clientId it was posted with, and for a top-level message who resolved its thread and when. A deleted message keeps its row; a purged one loses it. A delete of the row deletes them.

- **PageCommentsReactions** - On a table, one row per reaction a subject holds on a message, keyed by its number on the row, which orders reactions: the message, the emoji, the subject and when. unreact deletes the caller's; a delete or a purge of the message deletes them, and so does a delete of the row.

- **PageCommentsReads** - On a table, one row per subject that has a read marker on the row's conversation, keyed by the subject: the greatest stand of the top-level messages it has read, and when it last moved. markRead and a subject's own top-level message move it, never back. A delete of the row deletes them.

- **PageDeadline** - The deadlines Page's behaviors arm, one message per row, use and deadline, due when it falls due (D103).

- **PageMentionedPeople** - The people the documents of each Page row mention, which a trigger keeps (#1348).

- **PageMentions** - One message for each write of a page whose documents mention someone new.

- **PageRankEnds** - On a table, one row per group, kept for the table as a whole: the lowest and the highest position the group has given, which a delete leaves where they were, and how many placements it has made. Every placement writes it held to the version it read, so two at once never take one position.

- **PageReferences** - The rows each Page row points at, by their table and key, each with a role, which a target's delete clears (D154).

- **Person** - A person who signs in.

- **SearchIndex** - The search index of the database's @searchable tables (D155): one row per record, its text, an optional embedding, and the columns its audience check reads.

- **SearchIndexing** - One message per page whose words changed.

- **Session** - A signed-in session: the user it signs in, the SHA-256 of its token, and when it ends.

- **ShareLink** - The links pages are opened by, and the addresses invited to them, whose
fields the build fills.

- **UserApiKey** - An API key: the user it calls as, its name, the SHA-256 of its token, and when it ends.

- **UserCredential** - A user's password hash, kept apart from the user row.

- **Workspace** - A tenant, resolved from the request's host.



## Development

### Building

```bash
bun run build
```

### Watching for Changes

```bash
bun run watch
```

### Cleaning

```bash
bun run clean
```

## Regeneration

```bash
superschematic build <service-dir>
```

Run from project root. Output: `types/typescript/fixture-share-db/` under the configured output root.

## Notes

- This is an auto-generated module. **DO NOT EDIT** these files manually.
- All validation is client-side only and should be considered a convenience feature.
- Server-side validation is always authoritative.
