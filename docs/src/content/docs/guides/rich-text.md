---
title: Rich text
description: A field that holds a document of headings, lists, tables, toggles, images, links to rows and blocks of your own, checked the same way in every language.
sidebar:
  order: 5.74
---

A `RichText` field (#1348) holds a document: paragraphs, headings, lists, tables, columns, callouts, toggles, images and links to rows, with marks on their text. The value is ProseMirror JSON, the format the ProseMirror and Tiptap editors read and write.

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

The column is `JSONB` on Postgres and `TEXT` on SQLite and D1. An optional field with no document is SQL `NULL`, and `null` in JSON. An empty document is `{"type":"doc"}`. To empty the document of a [`Collaborative`](/superschematic/guides/collaborative/) table, write `{"type":"doc","content":[]}`: its fields change by a merge patch, which keeps the old blocks when `content` is left out.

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
| `columns` | `column` | |
| `column` | blocks | `width`, a whole number from 1 to 100 |
| `table` | nothing, or its `tableColumn`s and then its `tableRow`s | `headerRow`, `headerColumn` |
| `tableColumn` | nothing | `align`, which is `left`, `center` or `right`; `width`, a whole number from 1 to 10000 |
| `tableRow` | `tableCell` | |
| `tableCell` | inline content | |

Inline content is text, `hardBreak`, and `mention` with a `table` and a `key`. The marks are `bold`, `italic`, `underline`, `strike`, `code`, `link` (`href`, `title`), `rowLink` (`table`, `key`) and `comment` (`thread`). A text may carry several `comment` marks with different threads, and every other mark once.

`listItem`, `taskItem`, `column`, `tableColumn`, `tableRow` and `tableCell` stand only in their own parent. Every other block stands wherever blocks do.

Any block may carry an `id` of 1 to 64 characters, unique in its document. A document is at most 32 blocks deep and holds at most 20000 nodes.

### Tables and columns

A table lists its columns, and then its rows (#1348):

```json
{ "type": "table", "attrs": { "headerRow": true }, "content": [
  { "type": "tableColumn" },
  { "type": "tableColumn", "attrs": { "align": "right", "width": 120 } },
  { "type": "tableRow", "content": [
    { "type": "tableCell", "content": [{ "type": "text", "text": "Item" }] },
    { "type": "tableCell", "content": [{ "type": "text", "text": "Price" }] }
  ] },
  { "type": "tableRow", "content": [
    { "type": "tableCell", "content": [{ "type": "text", "text": "Tea" }] },
    { "type": "tableCell" }
  ] }
] }
```

- **Cells and columns line up by place.** The first cell of each row is of the first column, and so on. So a row has one cell for each column, and an empty cell is written too.
- **A cell holds inline content**: text with any marks, `hardBreak` and `mention`. It holds no blocks, and no cell spans two columns or two rows.
- **Headers.** `headerRow` makes the cells of the first row headers, and `headerColumn` the first cell of each row. A table without them has none.
- **Columns.** `align` holds for each cell of the column. `width` is in pixels, and a column without one is as wide as the page makes it.
- **Limits.** A table has at most 64 columns. It has at least one column and one row, or no content at all: `{"type":"table"}` is an empty table. Its rows are one block deeper than the table and its cells two. Each column, row and cell counts as a node of the document.

`columns` puts blocks side by side. Each `column` holds blocks of any kind, a table or more columns among them. Its `width` is its share beside the other columns' shares, so 30 and 60 make the second twice as wide as the first. Columns without a width share alike.

## Blocks of your own

A class marked `@block` is a block. Its name is the block's type and its fields are the block's attributes. `content: 'none'` is a block that is whole in itself, and `content: 'blocks'` one that holds other blocks. A field names each block it allows.

- An attribute is a string, a number, a boolean, an enum, a scalar JSON Schema can describe, or a list of those. `Validate` rules apply.
- A `Relation<T>` attribute holds the key of a row of T as a string. It makes no column and no foreign key, so a row that is deleted leaves its key behind in the document.
- The class is no table, and no field may have it as its type.

## What the build checks

The build refuses a `RichText` field that is a key, a list or a map, `Encrypted<T>`, or has a default. It refuses a block named as a standard block is, in any case of its letters: a class `Table` or `Columns` needs another name. It refuses two blocks of one name, and a reference to a table of another service or one without a single key. Each error says what to write instead.

## How a document is checked

The generated validators check a document, and so do the repositories before they write one. A refused document names each problem by where it is and what it is:

```json
{ "field": "body", "validator": "richText", "message": "/content/0/attrs/level: bad_attr" }
```

The path is a JSON Pointer into the document. The codes are `not_a_document`, `unknown_version`, `unknown_type`, `wrong_place`, `unknown_attr`, `bad_attr`, `unknown_mark`, `duplicate_mark`, `duplicate_id`, `bad_url`, `bad_table`, `empty_text`, `too_deep` and `too_large`. An API answers a body with one with 400, and so it does when an operation you wrote hands a repository such a document. An error lists 20 problems at most and says how many are left.

`bad_table` is a table whose parts do not line up. It is at the table when that has no column, no row or more than 64 columns, and at each row whose cells are not as many as the table's columns.

A link's `href` is an `http`, `https` or `mailto` address, a path that starts with one `/`, or a `#` anchor. An image's `src` is an `http` or `https` address or such a path. Any other scheme is `bad_url`, `javascript:` among them however it is written.

No text of a document may hold a NUL character or half of a surrogate pair, since Postgres stores neither. A live draft leaves a NUL out.

## In each language

| | Type | Check, text, references |
| --- | --- | --- |
| TypeScript | `RichTextDocument<Blocks>`, a union of node types with your blocks' attributes typed | `checkRichText`, `richTextPlainText`, `richTextRefs` |
| Go | `RichText`, the JSON as it was written; `Decode()` gives nodes | `Check`, `PlainText`, `Refs` |
| Rust | `RichText` over `serde_json::Value`; `decode()` gives nodes | `check`, `plain_text`, `refs` |
| Python | `RichText`, a `dict` | `check`, `plain_text`, `refs` |

A read followed by a write keeps the document as it was. The plain text is the text of each text block, and of each cell of a table, on a line of its own. The references are the rows that its row links, mentions and blocks name.

OpenAPI, the generated SDKs and MCP tools describe the field as an object, with the blocks it takes in its description. They do not spell out the nested nodes, since a block holds blocks.

## In generated UI

A generated record or page shows a document as read-only plain text. A generated form leaves out an optional `RichText` field, and the build says so. A required one is a text area of its JSON, which starts as `{"type":"doc"}`. Put an editor in its place.

## Search

`@searchable` may name a `RichText` field in `body`, and not as its `title` or `scope`. The index holds the document's plain text (#1348): the words of its paragraphs, headings, code and table cells, and an image's `alt` and a file's `name`. A search finds those words, and never the names of blocks, marks or attributes, a link's address or a mention's key.

A write of the document enqueues its row, as a write of any indexed field does, and `reindexSearch` reads documents too. A Collaborative document is indexed when its draft commits. [Search across tables](/superschematic/guides/database-tables/#search-across-tables) says the rest. The [linked pages guide](/superschematic/guides/linked-pages/) shows a search over documents.

## Links and backlinks

A document points at rows: with a `rowLink` mark, a `mention`, and each `Relation` attribute of a block of your own. When its table also declares [`@references`](/superschematic/guides/database-tables/#references-and-files-on-any-row), the database keeps those rows as references of the row that holds the document (#1348). A page then finds the pages that link to it. There is no option to set.

```ts
@audience<Page>({ owner: 'owner' })
@references<Page>({ tables: [Page, Invoice], cleared: ReferenceCleared })
export abstract class Page {
  @key id: AutoGenerate<Identity.UUID>;
  title: string;
  body?: RichText<{ blocks: [InvoiceCard] }>;
  owner: Identity.UUID;
}
```

```ts
const plan = await orm.page.createOne({ title: 'Plan', owner: alice });
const notes = await orm.page.createOne({
  title: 'Notes',
  owner: alice,
  body: {
    type: 'doc',
    content: [{
      type: 'paragraph',
      content: [
        { type: 'text', text: 'See ' },
        { type: 'text', text: 'the plan', marks: [{ type: 'rowLink', attrs: { table: 'Page', key: plan.id } }] },
      ],
    }],
  },
});

const { items } = await orm.references.referencedBy({ table: 'Page', key: plan.id });
// [{ table: 'Page', key: notes.id, via: 'reference', role: '@document' }]
```

A trigger keeps the references in the transaction of the write. It covers every way to write the row: each language's repositories, a bulk write, a Collaborative commit and plain SQL. A write that leaves the links as they were changes no reference.

- **Roles.** A document's references have the role `@document`. It is `DOCUMENT_ROLE` in TypeScript, `rowrefs.DocumentRole` in Go and `rowfeatures::DOCUMENT_ROLE` in Rust. The ones your app adds have any other role. `add`, `remove` and `file` refuse `@document`, and a `remove` with no role leaves a document's references in place. `maxPerRow` counts your app's alone.
- **Several documents.** The references of a row are those of all its `RichText` fields together, each target once.
- **Which rows.** Only a row of a table that `tables` lists, and one that is there. Of a `@tenantScoped` table, only a row of the same tenant. The document keeps every other link, and no error is raised.
- **A row that comes later.** A link to a row that does not exist yet becomes a reference at the next write of the document. On SQLite and D1 this includes a link to a row that the same statement inserts later.
- **Deletes.** A target's delete clears the reference and sends a `cleared` message with the role `@document`. The document still names the row. A soft-deleted target or page is left out of every read, and its references come back with it.
- **Merges.** `mergeInto` moves the reference to the row that stays. The document still names the row that is gone, so the next write of the document drops the reference. Change the link when you merge.
- **Who sees them.** Reads keep to what the caller may read, as for any reference. A backlink from a page the reader may not see is left out. The document itself is shown whole: a reader of it sees the `table` and `key` of every link and mention, also of a row they may not read. Give such a table keys that say nothing, as a UUID does.

A migration that adds `@references` or a `RichText` field to a table with rows reads the documents there are, and one that takes either away deletes the `@document` references the documents no longer hold ([Migrations](/superschematic/reference/migrations/)).

To build the references of every document again, set the field to itself:

```sql
UPDATE page SET body = body;
```

On a `@versioned` table this adds a version of each row.

The trigger reads the whole document. For one of 200, 1000 and 3000 blocks a write takes about 1, 4 and 14 ms longer on Postgres, and about 1.5, 6 and 19 ms on SQLite.

## Mentions of people

A `mention` names a row, and `@mentions` on the table says which table's rows are people (#1348). Each person a write newly mentions is told, if they may read the row, and the writer hears who may not. [Tell the people a page mentions](/superschematic/guides/sharing/#tell-the-people-a-page-mentions) says how.

## Edit together

A table's [`Collaborative`](/superschematic/guides/collaborative/) may name a `RichText` field among its `fields`.

## In the browser

`@superschematic/richtext` is an editor's half of the field. It binds a [ProseMirror](https://prosemirror.net/) or [Tiptap](https://tiptap.dev/) editor to the draft of a `Collaborative` table, so several people edit one document at once, and it renders a document to HTML. [Build linked, collaborative pages](/superschematic/guides/linked-pages/) goes from a schema to such an editor, and the package's [README](https://github.com/parable-work/superschematic/tree/main/runtime/richtext/typescript#readme) has the whole API.

```ts
import { Editor } from '@tiptap/core';
import { LoroDoc } from 'loro-crdt';
import { bindRichText, type RichTextBinding } from '@superschematic/richtext';
import { richTextExtensions } from '@superschematic/richtext/tiptap';
import '@superschematic/richtext/style.css';

let binding: RichTextBinding | undefined;
const session = createCollaborativeSession(bindCollaborativeRow(sdk.page.collaborative, pageId), {
  createDoc: () => new LoroDoc(),
  onPresence: event => binding?.receivePresence(event),
  onReset: ({ doc }) => binding?.rebind(doc),
});
await session.connect();

binding = bindRichText({
  doc: session.doc,
  field: 'body',
  spec: PageViewBodyRichText['x-rich-text'], // from the types package's validators
  user: { name: 'Ann' },
  sendPresence: state => session.sendPresence(state),
});
const editor = new Editor({ element, extensions: richTextExtensions(binding) });
```

- Bind after `session.connect()`, which replaces `session.doc`. After a second `connect`, and in `onReset`, call `binding.rebind(session.doc)`.
- `richTextExtensions` stands in for StarterKit. Leave out extensions that edit the document on their own, such as `TrailingNode` and `UniqueID`, and any second history.
- With ProseMirror alone, give `binding.plugins()` to the editor's state and open it on `binding.document()`.
- A mention shows `@`, and a block of your own its name, until you draw it with a node view. A document holds a row's id and not its title.

### Markdown shortcuts

Markdown typed in the editor becomes what it stands for. This is on in an editor over ProseMirror and over Tiptap. `binding.plugins({ shortcuts: false })` and `richTextExtensions(binding, { shortcuts: false })` turn it off.

| Typed | Makes |
| --- | --- |
| `# ` to `###### ` at the start of a paragraph | a heading of that level |
| `- `, `* ` or `+ ` | a list. It goes on in the list right before it |
| `1. ` or `1) ` | a numbered list that starts at that number |
| `[ ] ` or `[x] `, also after `- ` | a task |
| `> ` | a quote |
| <code>\`\`\`ts</code> and a space or Enter | a code block, with its language |
| `---` | a line across the page |
| `**bold**`, `__bold__`, `*italic*`, `_italic_`, `~~struck~~`, <code>\`code\`</code> | the marked words |
| `[words](https://example.com)` | a link, if a document may hold its address |

A shortcut is an edit of its own. One undo gives the characters back. Nothing changes inside a code block or in words marked as code.

### Comments

`annotate` hangs a comment's thread on a phrase, and `binding.selectedPhrase()` reads the selection as `annotate` takes it. `commentRanges(editor.state.doc)` lists the phrases under comments, for a sidebar. A person with the level `comment` may annotate a document they cannot edit. Any of them may also take away the mark of another person's thread.

### A document as HTML

`renderRichText` from `@superschematic/richtext/render` needs no DOM, no editor and no Loro, so it runs in a server or a Worker. It escapes every value and checks every url. You give it a row's title and address, and the HTML of your own blocks.

### Limits

- An edit you made in a block that someone has moved since cannot be undone. Undo takes back your own edits alone.
- When two people cut the same block and each pastes it, its text is there twice. Dragging a block moves it, whoever else drags it.
- Text that someone types right beside a word you are composing with an input method ends the composition, and the word may show twice.
- A cursor's name comes from the other person's browser, and proves nothing about who it is.
