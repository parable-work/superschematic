// What the database keeps of a RichText document (#1348), end to end on
// fixture-rich-derive-db: a page's links as references of the page, and
// its words in the search index. TestRichDeriveEndToEnd and
// TestRichDeriveEndToEndOnSQLite generate the package, type-check it and
// run these cases through the generated repositories, on Postgres and on
// SQLite (dialect.ts). drain() runs what the queue's worker runs: each
// ready message of the SearchIndexing queue, handed to indexSearch.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import type { Principal } from '@superschematic/http-runtime';
import { DOCUMENT_ROLE, RowFeatureError, indexSearch, reindexSearch, searchTables, uuidToDb } from '@superschematic/http-runtime/d1';
import type { FixtureRichDeriveDbOrm } from './orm';
import { available, featureDatabase, ormEntry, type FeatureDatabase } from './dialect';
import { alice, bob } from './harness';

const user = (subject: string): Principal => ({ subject, permissions: [] });

/** A document of one paragraph for each of paragraphs, a string of it its text. */
const doc = (...paragraphs: (string | object)[][]) => ({
  type: 'doc',
  content: paragraphs.map(content => ({
    type: 'paragraph',
    content: content.map(node => (typeof node === 'string' ? { type: 'text', text: node } : node)),
  })),
});
const linkTo = (table: string, key: string, text: string) => ({ type: 'text', text, marks: [{ type: 'rowLink', attrs: { table, key } }] });
const mention = (table: string, key: string) => ({ type: 'mention', attrs: { table, key } });

describe.skipIf(!available)("a document's links and words", () => {
  let db: FeatureDatabase;
  let orm: FixtureRichDeriveDbOrm;

  beforeAll(async () => {
    db = await featureDatabase('ts_rich_derive');
    orm = (await ormEntry<FixtureRichDeriveDbOrm>()).createOrm(db.source, alice);
  });
  afterAll(() => db?.drop());

  const page = async (title: string, body: unknown = null, more: object = {}, owner = alice) =>
    (await orm.asSystem().page.createOne({ title, owner, body, ...more } as never)).id as string;
  const backlinks = async (table: string, key: string, as: string = alice) =>
    [...(await orm.as(user(as)).references.referencedBy({ table, key })).items].sort((a, b) => (a.key + a.role < b.key + b.role ? -1 : 1));
  const documentLink = (table: string, key: string) => ({ table, key, via: 'reference', role: DOCUMENT_ROLE });
  const drain = async (): Promise<string[]> => {
    const { rows } = await db.raw('DELETE FROM search_indexing_queue RETURNING source_table, source_key');
    for (const row of rows) await indexSearch(orm as never, { sourceTable: row.source_table, sourceKey: row.source_key });
    return rows.map(row => row.source_table);
  };
  const found = async (q: string, as: string = alice) => (await searchTables(orm as never, user(as), { q, limit: 100 })).items.map(hit => hit.key).sort();

  test('a page that links to another is in its backlinks until the link goes', async () => {
    // The rich text guide's snippet, under Links and backlinks.
    const plan = await orm.page.createOne({ title: 'Plan', owner: alice } as never);
    const notes = await orm.page.createOne({
      title: 'Notes',
      owner: alice,
      body: doc(['See ', linkTo('Page', plan.id, 'the plan'), '.']),
    } as never);

    const { items } = await orm.references.referencedBy({ table: 'Page', key: plan.id });
    // [{ table: 'Page', key: notes.id, via: 'reference', role: '@document' }]
    expect(items).toEqual([documentLink('Page', notes.id)]);

    // Another text with the link in it changes no reference: the row is the
    // one there was.
    const held = async () => (await orm.references.of({ table: 'Page', key: notes.id })).map(({ id, to, role }) => ({ id, to, role }));
    const before = await held();
    expect(before).toEqual([{ id: expect.any(String), to: { table: 'Page', key: plan.id }, role: DOCUMENT_ROLE }]);
    await orm.page.updateOne(notes.id, { body: doc(['Read ', linkTo('Page', plan.id, 'the plan'), ' first.'], ['More.']) } as never);
    expect(await held()).toEqual(before);

    // A second row in the same document, then the first link gone.
    await orm.asSystem().topic.createOne({ slug: 'intro', title: 'Intro' } as never);
    await orm.page.updateOne(notes.id, { body: doc([linkTo('Page', plan.id, 'plan')], [mention('Topic', 'intro')]) } as never);
    expect(await backlinks('Topic', 'intro')).toEqual([documentLink('Page', notes.id)]);
    await orm.page.updateOne(notes.id, { body: doc([mention('Topic', 'intro')]) } as never);
    expect(await backlinks('Page', plan.id)).toEqual([]);
    expect(await backlinks('Topic', 'intro')).toEqual([documentLink('Page', notes.id)]);
    await orm.page.updateOne(notes.id, { body: null } as never);
    expect(await backlinks('Topic', 'intro')).toEqual([]);
  });

  test("an app's references and a document's do not touch one another", async () => {
    const plan = await page('Plan');
    const notes = await page('Notes', doc([linkTo('Page', plan, 'plan')]));
    const from = { table: 'Page', key: notes };
    const to = { table: 'Page', key: plan };
    await orm.references.add({ from, to });
    await orm.references.add({ from, to, role: 'source' });
    const added = ['', 'source'].map(role => ({ table: 'Page', key: notes, via: 'reference', role }));
    expect(await backlinks('Page', plan)).toEqual([added[0]!, documentLink('Page', notes), added[1]!] as never);

    // The document's role is its own: an app neither adds nor removes it,
    // and a remove of every role leaves it.
    await expect(orm.references.add({ from, to, role: DOCUMENT_ROLE })).rejects.toBeInstanceOf(RowFeatureError);
    await expect(orm.references.remove({ from, to, role: DOCUMENT_ROLE })).rejects.toBeInstanceOf(RowFeatureError);
    // A document that loses its link leaves the app's.
    await orm.page.updateOne(notes, { body: doc(['No link.']) } as never);
    expect(await backlinks('Page', plan)).toEqual(added as never);
    await orm.page.updateOne(notes, { body: doc([linkTo('Page', plan, 'plan')]) } as never);
    expect(await orm.references.remove({ from, to })).toBe(2);
    expect(await backlinks('Page', plan)).toEqual([documentLink('Page', notes)]);

    // maxPerRow (3) counts the app's references, not the document's.
    const targets = await Promise.all([1, 2, 3, 4].map(n => page(`Target ${n}`)));
    await orm.page.updateOne(notes, { body: doc(targets.map(key => linkTo('Page', key, 'x'))) } as never);
    for (const key of targets.slice(0, 3)) await orm.references.add({ from, to: { table: 'Page', key } });
    await expect(orm.references.add({ from, to: { table: 'Page', key: targets[3]! } })).rejects.toBeInstanceOf(RowFeatureError);
    expect(await backlinks('Page', targets[3]!)).toEqual([documentLink('Page', notes)]);
  });

  test('a backlink from a page its reader may not see stays hidden, and a deleted page has none', async () => {
    const plan = await page('Plan');
    const open = await page('Open', doc([linkTo('Page', plan, 'plan')]));
    const secret = await page('Secret', doc([linkTo('Page', plan, 'plan')]), { audience: 'private' }, bob);
    expect(await backlinks('Page', plan, bob)).toEqual([documentLink('Page', open), documentLink('Page', secret)].sort((a, b) => (a.key < b.key ? -1 : 1)));
    expect(await backlinks('Page', plan, alice)).toEqual([documentLink('Page', open)]);

    // Page is soft-deleted: its backlink leaves with it, and comes back.
    await orm.asSystem().page.deleteOne(open);
    expect(await backlinks('Page', plan, alice)).toEqual([]);
    await db.raw('UPDATE page SET deleted_at = NULL WHERE id = $1', [uuidToDb(open)]);
    expect(await backlinks('Page', plan, alice)).toEqual([documentLink('Page', open)]);

    // A topic is deleted for good: the reference goes, one message tells of
    // it, and the document still names the topic and is written as before.
    await orm.asSystem().topic.createOne({ slug: 'gone', title: 'Gone' } as never);
    const about = await page('About', doc([mention('Topic', 'gone')]));
    await orm.asSystem().topic.deleteOne('gone');
    expect(await orm.references.of({ table: 'Page', key: about })).toEqual([]);
    const { rows } = await db.raw(`SELECT "role", target_table, target_key FROM reference_cleared_queue`);
    expect(rows).toContainEqual({ role: DOCUMENT_ROLE, target_table: 'Topic', target_key: 'gone' });
    const kept = await orm.page.updateOne(about, { title: 'About it' } as never);
    expect(JSON.stringify((kept as { body: unknown }).body)).toContain('gone');
  });

  test('a Collaborative commit keeps the references of the document it commits', async () => {
    const plan = await page('Plan');
    const board = (await orm.asSystem().board.createOne({ title: 'Board', body: doc(['Hello.']) } as never)).id as string;
    const edit = (edits: object[]) =>
      (orm.withBehaviorCaller({ subject: alice, permissions: [] }).board as any).collaborative.editDocument(board, { field: 'body', format: 'json', edits });
    await edit([{ insert: doc([linkTo('Page', plan, 'plan')]), at: 'end' }]);
    expect(await backlinks('Page', plan)).toEqual([documentLink('Board', board)]);
    await edit([{ replaceText: 'Hello.', with: 'Good morning.' }]);
    expect(await backlinks('Page', plan)).toEqual([documentLink('Board', board)]);
    await edit([{ setDocument: doc(['Bye.']) }]);
    expect(await backlinks('Page', plan)).toEqual([]);
  });

  test("search finds the words of a document its reader may see, and not its JSON's", async () => {
    await drain();
    const invoice = (await orm.asSystem().invoice.createOne({ number: 'I-1' } as never)).id as string;
    const body = {
      type: 'doc',
      content: [
        { type: 'heading', attrs: { level: 1 }, content: [{ type: 'text', text: 'Wal' }, { type: 'text', text: 'nut', marks: [{ type: 'bold' }] }] },
        { type: 'image', attrs: { src: 'https://files.example.test/hidden.png', alt: 'A sycamore' } },
        { type: 'InvoiceCard', attrs: { invoice } },
      ],
    };
    const open = await page('Open', body);
    const secret = await page('Secret', body, { audience: 'private' }, bob);
    expect(await drain()).toEqual(['Page', 'Page']);
    // A word split over two runs is one word.
    expect(await found('walnut', bob)).toEqual([open, secret].sort());
    expect(await found('walnut', alice)).toEqual([open]);
    expect(await found('sycamore', alice)).toEqual([open]);
    for (const word of ['heading', 'paragraph', 'attrs', 'bold', 'src', 'hidden', 'invoice', 'invoicecard', 'content']) {
      expect([word, await found(word, bob)]).toEqual([word, []]);
    }

    // A write of the document alone reaches the index, and a rebuild reads
    // it too.
    await orm.asSystem().page.updateOne(open, { body: doc(['Juniper']) } as never);
    expect(await drain()).toEqual(['Page']);
    expect(await found('walnut', alice)).toEqual([]);
    expect(await found('juniper', alice)).toEqual([open]);
    await db.raw('DELETE FROM search_index');
    expect(await found('juniper', alice)).toEqual([]);
    await reindexSearch(orm as never, { tables: ['Page'] });
    expect(await found('juniper', alice)).toEqual([open]);
  });
});
