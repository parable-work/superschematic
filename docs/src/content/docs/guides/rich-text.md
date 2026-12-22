---
title: Rich text
description: A field that holds a document of headings, lists, toggles, images, links to rows and blocks of your own, checked the same way in every language.
sidebar:
  order: 5.74
---

A `RichText` field (#1348) holds a document: paragraphs, headings, lists, callouts, toggles, images and links to rows, with marks on their text. The value is ProseMirror JSON, the format the ProseMirror and Tiptap editors read and write.

## Declare a field

```ts
import { Identity } from 'superscalar';
import { AutoGenerate, Relation, RichText, block, key } from '@superschematic/db';
import { Validate } from '@superschematic/schema';

export abstract class Invoice {
  @key id: AutoGenerate<Identity.UUID>;
  number: string;
}

@block({ content: 'none' })
export abstract class InvoiceCard {
  invoice: Relation<Invoice>;
  note?: Validate<string, { maxLength: 200 }>;
}

export abstract class Page {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  body: RichText<{ blocks: [InvoiceCard] }>;
  summary?: RichText;
}
```

The column is `JSONB` on Postgres and `TEXT` on SQLite and D1. An optional field with no document is SQL `NULL`, and `null` in JSON. An empty document is `{"type":"doc"}`.

An API's `@source` view or input declares the field as `RichText`, imported from `@superschematic/schema`, and takes its column's blocks.

## What a document holds

```json
{
  "type": "doc",
  "attrs": { "version": 1 },
  "content": [
    { "type": "heading", "attrs": { "level": 2 }, "content": [{ "type": "text", "text": "Terms" }] },
    { "type": "paragraph", "content": [
      { "type": "text", "text": "Net " },
      { "type": "text", "text": "30 days", "marks": [{ "type": "bold" }] }
    ] },
    { "type": "InvoiceCard", "attrs": { "invoice": "0b9e6f0c-6a55-4d0c-9d7e-2f6d3a2a9b11" } }
  ]
}
```

| Block | Holds | Attributes |
| --- | --- | --- |
| `paragraph` | inline content | |
| `heading` | inline content | `level`, 1 to 6 |
| `codeBlock` | text with no marks but `comment` | `language` |
| `blockquote` | blocks | |
| `callout` | blocks | `icon` |
| `toggle` | blocks, the first of which a closed toggle shows | `open` |
| `bulletList` | `listItem` | |
| `orderedList` | `listItem` | `start` |
| `taskList` | `taskItem` | |
| `listItem` | blocks | |
| `taskItem` | blocks | `checked` |
| `horizontalRule` | nothing | |
| `image` | nothing | `src` or `attachment`, exactly one; `alt`, `title` |
| `file` | nothing | `attachment`, `name` |

Inline content is text, `hardBreak`, and `mention` with a `table` and a `key`. The marks are `bold`, `italic`, `underline`, `strike`, `code`, `link` (`href`, `title`), `rowLink` (`table`, `key`) and `comment` (`thread`). A text may carry several `comment` marks with different threads, and every other mark once.

Any block may carry an `id` of 1 to 64 characters, unique in its document. A document is at most 32 blocks deep and holds at most 20000 nodes.

## Blocks of your own

A class marked `@block` is a block. Its name is the block's type and its fields are the block's attributes. `content: 'none'` is a block that is whole in itself, and `content: 'blocks'` one that holds other blocks. A field names each block it allows.

- An attribute is a string, a number, a boolean, an enum, a scalar JSON Schema can describe, or a list of those. `Validate` rules apply.
- A `Relation<T>` attribute holds the key of a row of T as a string. It makes no column and no foreign key, so a row that is deleted leaves its key behind in the document.
- The class is no table, and no field may have it as its type.

## What the build checks

The build refuses a `RichText` field that is a key, a list or a map, `Encrypted<T>`, or has a default. It refuses a block named as a standard block is, two blocks of one name, and a reference to a table of another service or one without a single key. Each error says what to write instead.

## How a document is checked

The generated validators check a document, and so do the repositories before they write one. A refused document names each problem by where it is and what it is:

```json
{ "field": "body", "validator": "richText", "message": "/content/0/attrs/level: bad_attr" }
```

The path is a JSON Pointer into the document. The codes are `not_a_document`, `unknown_version`, `unknown_type`, `wrong_place`, `unknown_attr`, `bad_attr`, `unknown_mark`, `duplicate_mark`, `duplicate_id`, `bad_url`, `empty_text`, `too_deep` and `too_large`. An API answers a body with one with 400. An error lists 20 problems at most and says how many are left.

A link's `href` is an `http`, `https` or `mailto` address, a path that starts with one `/`, or a `#` anchor. An image's `src` is an `http` or `https` address or such a path. Any other scheme is `bad_url`, `javascript:` among them however it is written.

## In each language

| | Type | Check, text, references |
| --- | --- | --- |
| TypeScript | `RichTextDocument<Blocks>`, a union of node types with your blocks' attributes typed | `checkRichText`, `richTextPlainText`, `richTextRefs` |
| Go | `RichText`, the JSON as it was written; `Decode()` gives nodes | `Check`, `PlainText`, `Refs` |
| Rust | `RichText` over `serde_json::Value`; `decode()` gives nodes | `check`, `plain_text`, `refs` |
| Python | `RichText`, a `dict` | `check`, `plain_text`, `refs` |

A read followed by a write keeps the document as it was. The plain text is each text block's text on a line of its own. The references are the rows that its row links, mentions and blocks name.

OpenAPI, the generated SDKs and MCP tools describe the field as an object, with the blocks it takes in its description. They do not spell out the nested nodes, since a block holds blocks.

## In generated UI

A generated record or page shows a document as read-only plain text. A generated form leaves out an optional `RichText` field, and the build says so. A required one is a text area of its JSON, which starts as `{"type":"doc"}`. Put an editor in its place.

## Search

`@searchable` may name a `RichText` field in `body`, and not as its `title` or `scope`. The index leaves its text out for now: a match is by the row's other fields.

## Edit together

A table's [`Collaborative`](/superschematic/guides/collaborative/) may name a `RichText` field among its `fields`.
