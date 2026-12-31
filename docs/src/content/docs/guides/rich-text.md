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
- **Merges.** `mergeInto` moves the reference to the row that stays and writes its key in the documents that named the other one, in drafts that people have open too ([A merge and the documents that name the row](/superschematic/guides/database-tables/#a-merge-and-the-documents-that-name-the-row)).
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
| `\|\|\| ` | a table of three rows and three columns |
| `**bold**`, `__bold__`, `*italic*`, `_italic_`, `~~struck~~`, <code>\`code\`</code> | the marked words |
| `[words](https://example.com)` | a link, if a document may hold its address |

A shortcut is an edit of its own. One undo gives the characters back. Nothing changes inside a code block or in words marked as code.

### Commands for tables and columns

A table is edited by commands. They are commands of a Tiptap editor, and the package exports each as a ProseMirror command of the same name.

```ts
editor.chain().focus().insertTable({ rows: 3, columns: 4 }).run();
editor.commands.addRowAfter();
editor.commands.setColumnAlign('right');
```

| Command | Does |
| --- | --- |
| `insertTable` | puts in an empty table, with a header row unless you say otherwise |
| `addRowBefore`, `addRowAfter`, `addColumnBefore`, `addColumnAfter` | adds a row or a column beside the selected cells |
| `deleteRow`, `deleteColumn`, `deleteTable` | takes out the selected rows, the selected columns or the table |
| `moveRowUp`, `moveRowDown`, `moveColumnLeft`, `moveColumnRight` | moves the selected rows or columns by one |
| `toggleHeaderRow`, `toggleHeaderColumn` | makes the first row or column headers, or plain cells again |
| `setColumnAlign`, `setColumnWidth` | sets a column's alignment, or its width in pixels. `null` takes it away |
| `insertColumns` | puts in empty columns side by side, two unless you give a number |
| `addSideColumn`, `removeSideColumn`, `unwrapColumns` | adds a column, takes one away and keeps its blocks, or makes plain blocks of them all |

Tab goes to the next cell, and from the last one to a new row. Shift-Tab goes back. Enter goes to the cell below, and from the last row to a line after the table. Shift-Enter starts a new line in the cell. Delete empties the selected cells and keeps the grid.

Cells copy and paste between tables, and to and from a spreadsheet or a web page. Two people may change one table at once. Where one adds a row and the other a column, both are there.

`style.css` draws a table's lines, and stacks columns on a narrow screen. A page that shows columns from `renderRichText` needs it too.

### Comments

`annotate` hangs a comment's thread on a phrase, and `binding.selectedPhrase()` reads the selection as `annotate` takes it. `commentRanges(editor.state.doc)` lists the phrases under comments, for a sidebar. A person with the level `comment` may annotate a document they cannot edit. Any of them may also take away the mark of another person's thread.

### A document as HTML

`renderRichText` from `@superschematic/richtext/render` needs no DOM, no editor and no Loro, so it runs in a server or a Worker. It escapes every value and checks every url. You give it a row's title and address, and the HTML of your own blocks.

### Limits

- An edit you made in a block, a row or a column that someone has moved since cannot be undone. Undo takes back your own edits, and with your words also what someone typed in the middle of them.
- A row, a column or a table you added stays when you undo it after someone wrote in it.
- A cell holds text, mentions and line breaks. It holds no lists or images, and cells cannot be merged. A table has at most 64 columns.
- A column's width has a command and no handle to drag.
- Others do not see your cursor in an empty cell until something is typed there. A comment's phrase stays within one row, or covers whole rows.
- When two people cut the same block and each pastes it, its text is there twice. Dragging a block moves it, whoever else drags it.
- Text that someone types right beside a word you are composing with an input method ends the composition, and the word may show twice.
- A cursor's name comes from the other person's browser, and proves nothing about who it is.

## From a Markdown column

A text column cannot become a `RichText` field in place: no cast in SQL makes a document of Markdown, and a [plan](/superschematic/reference/migrations/#text-that-becomes-a-document) that tries says so. Add the field beside the column, fill it, and drop the column later.

1. Add the field, optional, and deploy. From this release on, write `body` wherever you write `notes`.

   ```ts
   export abstract class Memo {
     @key id: AutoGenerate<Identity.UUID>;
     title: string;
     notes?: Text.Markdown;
     body?: RichText<{ blocks: [Badge] }>;
   }
   ```

2. Fill the rows there are, with one of the scripts below. They take the rows in batches, leave a row that has a document, and may run again.
3. Read `body` in place of `notes`. The converter also writes Markdown, for a client that still wants the text.
4. Remove `notes`. Its plan drops the column in the `contract` phase. A `body` that every row now has may lose its `?` at the same time.

The converter is the one `Collaborative` uses for `format: 'markdown'`. It reads any text and never fails: what is no Markdown, HTML for instance, stays as the text it is. Give it the field's spec, so it knows the tags of your own blocks. The types package has the spec.

In TypeScript:

```ts
import { initSync } from '@superschematic/rules';
import { InvalidValueError } from '@superschematic/http-runtime/postgres'; // or /d1
import { MemoBodyRichText } from '@example/memo-db-types';

const core = initSync();
const waiting = { body: { isNull: true }, notes: { isNull: false } };
let after: string | null = null;
do {
  const page = await orm.memo.findPage(waiting, { limit: 500, after });
  for (const memo of page.rows) {
    const body = core.documentFromMarkdown(memo.notes!, MemoBodyRichText);
    try {
      // The filter again: a row somebody has written since keeps its document.
      await orm.memo.updateMany({ id: { eq: memo.id }, ...waiting }, { body: body as typeof memo.body });
    } catch (error) {
      if (!(error instanceof InvalidValueError)) throw error;
      console.warn(memo.id, error.message);
    }
  }
  after = page.next;
} while (after !== null);
```

In Go, with `rules` from `runtime/rules/go` and `richtext` from `ir/richtext`:

```go
yes, no := true, false
waiting := orm.MemoFilter{Body: &orm.StringFilter{IsNull: &yes}, Notes: &orm.StringFilter{IsNull: &no}}
options := &orm.MemoPageOptions{Fields: orm.MemoFields{Id: true, Notes: true}, Limit: 500}
for {
	page, err := db.GetMemoRepository().FindPage(ctx, &waiting, options)
	if err != nil {
		return err
	}
	for _, memo := range page.Rows {
		body, err := rules.DocumentFromMarkdown(string(*memo.Notes), types.MemoBodyRichText.Schema())
		if err != nil {
			return err
		}
		// The filter again: a row somebody has written since keeps its document.
		row := waiting
		row.Id = &orm.UUIDFilter{Eq: memo.Id}
		_, err = db.GetMemoRepository().UpdateMany(ctx, &row, &orm.MemoUpdate{Body: (*types.RichText)(&body)})
		var refused *richtext.Error
		if errors.As(err, &refused) {
			log.Printf("%s: %v", *memo.Id, refused)
		} else if err != nil {
			return err
		}
	}
	if page.Next == nil {
		return nil
	}
	options.After = page.Next
}
```

In Rust, one batch, which answers where the next one starts. On SQLite the same methods have no `.await`. The converter is in `superschematic-rules-behaviors`, an unpublished crate: depend on it by the path your naming file gives in `[paths] rules_behaviors_rust`.

```rust
use superschematic_rules_behaviors::document;

fn waiting() -> MemoFilter {
    MemoFilter {
        notes: Some(Text { is_null: Some(false), ..Text::default() }),
        body: Some(Equals { is_null: Some(true), ..Equals::default() }),
        ..MemoFilter::default()
    }
}

async fn fill_page(
    repos: &postgres::Repositories<'_, Transaction<'_>>,
    after: Option<Value>,
) -> Result<Option<Value>, Error> {
    let memos = repos.memo()?;
    let page = memos.find_page(Some(&waiting()), &PageOptions { after, limit: Some(500), ..PageOptions::default() }).await?;
    for memo in page.rows {
        let notes = memo.notes.unwrap_or_default();
        let body = document::from_markdown(&notes, Some(MEMO_BODY_RICH_TEXT.schema()));
        // The filter again: a row somebody has written since keeps its document.
        let row = MemoFilter { id: Some(Equals { eq: Some(memo.id), ..Equals::default() }), ..waiting() };
        let update = MemoUpdate { body: Some(Some(RichText(body))), ..MemoUpdate::default() };
        match memos.update_many(Some(&row), &update).await {
            Err(Error::Invalid(reason)) => eprintln!("{:?}: {reason}", memo.id),
            written => drop(written?),
        }
    }
    Ok(page.next)
}
```

A write is checked as any other, so the field may refuse a document the converter has read. The reasons are a tag of your own block without an attribute the block must have, one block id given twice, a text nested past 32 blocks, or one of more than 20000 nodes. The script names such a row and goes on. Mend its text and run the script again.

To write a document as Markdown, use `core.documentToMarkdown(body, MemoBodyRichText)`, `rules.DocumentToMarkdown(body, types.MemoBodyRichText.Schema(), rules.DocumentMarkdownOptions{})` or `document::to_markdown(&body, Some(MEMO_BODY_RICH_TEXT.schema()), false)`. A value that is no document is refused, with its problems named. The option `ids`, which is `true` in place of `false` in Rust, writes each block's id in a comment before it.

### When people have drafts open

On a [`Collaborative`](/superschematic/guides/collaborative/) table, a write of the row starts the draft again from the value written. That holds for every field of `fields` that is plain text, a list or a map, and for each document the write changes: typing in them that nobody has committed is gone. So do this:

- Fill `body` before you add it to `fields`. Until then its writes touch no draft. When it joins `fields`, people edit it from the row's value, and their drafts of the other fields stay as they are.
- When `notes` is in `fields` too, commit each row's draft before you read its text. What people type in `notes` after that is not in `body`, so take the old editor away first.
- When `body` is in `fields` already, commit the draft, read the row again, and leave a row whose document somebody has begun. Fence the write on the version you read:

```ts
const memos = orm.withBehaviorCaller({ subject: 'backfill', permissions: [] }).sharedMemo;
await memos.collaborative.commit(id, {}); // does nothing to a row with no draft
const memo = (await memos.getOne(id))!;
if (memo.body == null && memo.notes != null) {
  const body = core.documentFromMarkdown(memo.notes, SharedMemoBodyRichText);
  await memos.updateOneIfVersion(id, memo._version, { body: body as typeof memo.body });
}
```

The commit is refused (`invalid_draft`) while a draft breaks a rule. Leave that row to the people who edit it, and run the script again.

Go has `Collaborative().Commit`, `GetOne` and `UpdateOneIfVersion`, and Rust `shared_memo_collaborative()?.commit`, `get_one` and an `update_one` with `expected_version`.

## From another editor

`@superschematic/richtext/adopt` turns what another ProseMirror or Tiptap editor wrote into a document, in TypeScript. It needs no DOM, no editor and no Loro, so a script can run it.

```ts
import { fromLoroProseMirror, fromProseMirror } from '@superschematic/richtext/adopt';

const body = fromProseMirror(row.content, PageBodyRichText); // the editor's JSON
const draft = fromLoroProseMirror(doc.getMap('doc'), PageBodyRichText); // a draft kept by loro-prosemirror
```

The second argument is the field's spec, for the blocks of your own. The result passes the field's check whatever goes in, and no text is lost. What a document has no place for changes like this:

| In the other editor | In the document |
| --- | --- |
| `bullet_list`, `code_block`, `strong`, `em` and the like | the document's names: `bulletList`, `codeBlock`, `bold`, `italic` |
| a node the document does not have | what it holds. One that holds nothing leaves its label, title or value, as a link when it has an address |
| a mark or an attribute the document does not have, such as a color | left out, and the text stays |
| an image inside a paragraph | a block between two paragraphs |
| an image whose `src` a document cannot hold, such as `data:` | its alt text. Upload the file first to keep the picture |
| `details` | `toggle` |
| a list right inside a list | a list in the item before it |
| list items with a `checked` attribute | a `taskList` |
| `tableHeader` cells | `headerRow` or `headerColumn`, when the whole first row or column has them |
| `colspan` and `rowspan` | empty cells in the places they covered |
| paragraphs, lists or images in a table cell | lines in the cell, and a link for an image |
| a mention without a `table` and a `key` | the text it showed |
| blocks deeper than 32, or past 20000 nodes | less deep, or one paragraph of their text |

Move the rows as [from a Markdown column](#from-a-markdown-column): a new field beside the old one, filled in batches. If the old field is `Generic.JSON`, you may keep the column, since both are JSON in it. Convert every row before you change the field's type, because a plan has no step for that change and does not check the rows. `checkRichText` from the types package says which rows are not documents yet.

A `loro-prosemirror` draft has another layout than a `Collaborative` draft, so its history does not move. Convert each draft, write the result to the row, and people go on from there. Two people who have the old editor open cannot edit with those in the new one.
